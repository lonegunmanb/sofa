package session

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
)

// OutcomeStatus classifies the completed state of a session phase.
type OutcomeStatus string

const (
	OutcomeSucceeded      OutcomeStatus = "succeeded"
	OutcomeWaitingHuman   OutcomeStatus = "waiting_human"
	OutcomeAgentEscalated OutcomeStatus = "agent_escalated"
	OutcomePaused         OutcomeStatus = "paused"
)

// PhaseOutcome records the structured handoff/completion result emitted by a protocol or terminate tool.
type PhaseOutcome struct {
	Status          OutcomeStatus      `json:"status"`
	Summary         string             `json:"summary,omitempty"`
	ResultJSON      json.RawMessage    `json:"result_json,omitempty"`
	DecisionRequest *DecisionRequest   `json:"decision_request,omitempty"`
	PauseReason     string             `json:"pause_reason,omitempty"`
	Escalation      *EscalationRequest `json:"escalation,omitempty"`
	Payload         any                `json:"payload,omitempty"`
}

// HostToolKind classifies how GateController gates and accounts for a host tool.
type HostToolKind int

const (
	HostToolBusiness HostToolKind = iota
	HostToolReadOnly
	HostToolCheckpoint
	HostToolHandoff
	HostToolCompleteWork
	HostToolCustomTerminate
	HostToolLockedPhase
	HostToolBoardReply
)

// unansweredHumanBoardMessageRejection is the deterministic hard-gate message returned when the
// Agent tries to complete or terminate with human board messages still awaiting a reply.
func (g *GateController) unansweredHumanBoardMessageRejection() string {
	return "unanswered human board message(s) pending: call " +
		g.ToolNames().PostMessage + " to reply to the human operator on the node board before completing work"
}

const (
	handoffReadOnlyDenyReason        = "HANDOFF_DRAINING: read-only exploration is locked at the 80% context watermark; save pending edits and record a handoff checkpoint now with exact file:line:function coordinates, verified hypotheses, and the next edit."
	handoffGraceExhaustedDenyReason  = "HANDOFF_DRAINING: the non-read tool grace window is exhausted; record a handoff checkpoint now with exact file:line:function coordinates, verified hypotheses, and the next edit."
	handoffCheckpointReadyDenyReason = "HANDOFF_DRAINING: handoff checkpoint is already saved; stop calling tools and finish the current response immediately to switch to a new context."
)

// TurnAccounting summarizes tool activity observed during a single RunTurn.
type TurnAccounting struct {
	BusinessToolCalls int
	CheckpointCalls   int
	RejectedHandoffs  int
	// DeferredInterjections were drained while another non-host tool was in
	// flight and must be delivered at the next safe prompt boundary.
	DeferredInterjections []HumanInterjection
}

// GateControllerConfig configures a GateController for a session phase.
type GateControllerConfig struct {
	Hooks                 ControlHooks
	Quota                 *QuotaTracker
	CheckpointEveryRounds int
	CheckpointToolCalls   int
	CheckpointInterval    time.Duration
	Now                   func() time.Time
	WritablePaths         []string
	OnActivity            func()
	// Policy injects domain-specific roles, protocol tools, handoff, and locked-phase behavior.
	Policy SessionPolicy
	// ToolNames names the protocol control tools exposed by this phase. Empty fields use
	// neutral defaults.
	ToolNames ProtocolToolNames
	// HandoffPolicy injects context-watermark handoff behavior. A non-zero policy overrides
	// Policy.Handoff/HandoffForRole for every role.
	HandoffPolicy HandoffPolicy
	// LockedPhasePolicy injects strict locked-phase tool locking. When non-nil it takes
	// precedence over Policy.LockedPhase.
	LockedPhasePolicy *LockedPhasePolicy
	// ReadOnlyCheckpointRole marks this session as a read-only checkpoint role.
	ReadOnlyCheckpointRole bool
	// ReadOnlyBudgetExempt exempts this session from the read-only exploration budget.
	ReadOnlyBudgetExempt bool
	// ExemptProtocolTools lists explicit protocol tool names that never consume the read budget.
	ExemptProtocolTools []string
	// ForbiddenControlDirs lists workspace-relative control directories rejected by decision
	// writable-path grants. Empty falls back to .git and .nib.
	ForbiddenControlDirs []string
	// NoChangeGuidanceNote is appended to no-change checkpoint watchdog guidance when non-empty.
	NoChangeGuidanceNote string
	// SessionRole identifies the session phase role (for example "worker" or "reviewer").
	// Read-only roles are exempt from the no-change checkpoint watchdog.
	SessionRole string
	// InitialRecentDiaries seeds the bounded recent-checkpoint diary window restored from persisted
	// checkpoint records. It is ignored for read-only roles.
	InitialRecentDiaries []TimelineCheckpoint
	// NoChangeCheckpointSoftThreshold and NoChangeCheckpointHardThreshold configure the consecutive
	// no-change checkpoint watchdog. Values <= 0 use the package defaults.
	NoChangeCheckpointSoftThreshold int
	NoChangeCheckpointHardThreshold int
	// InitialUnrepliedHumanCount seeds the unreplied board-message hard gate when a restarted epoch
	// resumes a conversation that already contains unanswered human messages.
	InitialUnrepliedHumanCount int
	// OnEvent receives host-emitted events (human interjections, board replies).
	OnEvent func(runtime.Event)
	// BoardHooks persists Agent board replies. When nil the controller falls back to a ControlHooks
	// implementation of BoardMessageHooks, then to NoopControlHooks.
	BoardHooks BoardMessageHooks
	// SuppressHumanBoardGate keeps drained interjections out of the reply gate. A review-only
	// session has no board-reply tool and detects no human pause, so guidance is input only.
	SuppressHumanBoardGate bool
	// PauseRequested is the pull-based cooperative-pause signal. The controller asks it before every
	// tool call, so the run controller never has to push a signal into an in-flight session.
	PauseRequested func() bool
	// WorkspaceProbe supplies opaque physical workspace fingerprints after each tool call. Nil
	// disables physical progress detection while keeping the read budget active.
	WorkspaceProbe WorkspaceProbe
	// Scrub redacts secrets from recorded handoff summaries and continuation prompts. Nil
	// disables scrubbing.
	Scrub func(string) string
	// PermissionMode marks read-only sessions ("read_only") exempt from the read budget cap.
	PermissionMode string
	// ReadOnlyCallCap bounds read-only exploration without a workspace change. Values <= 0 use
	// DefaultReadOnlyCallCap.
	ReadOnlyCallCap int
	// PostCommitStallSoftThreshold and PostCommitStallHardThreshold bound consecutive tool calls
	// without any workspace file change. Values <= 0 use the package defaults.
	PostCommitStallSoftThreshold int
	PostCommitStallHardThreshold int
	// SupportsPostToolContext controls whether advisories are returned synchronously from
	// PostToolUseContext or buffered for the next PreToolUse/host-tool result.
	SupportsPostToolContext bool
	// DenyFeedbackMode controls whether pending advisories can be attached to PreToolUse deny output.
	DenyFeedbackMode runtime.DenyFeedbackMode
	// BuiltinTools is the v2 handshake builtin tool manifest.
	BuiltinTools []runtime.BuiltinToolSpec
	// ReadOnlyExecMode grades exec execution in read-only sessions: deny
	// (default), allow, or pure_read_only.
	ReadOnlyExecMode domain.ReadOnlyExecMode
	// FlushHook is invoked at host-tool drain barriers before checking activeNonHost.
	FlushHook runtime.FlushFunc
	// ProtocolVersion must be 2 (nib.harness.v2); v1 manifests are unsupported.
	ProtocolVersion uint32
	// MaxNonHostToolCalls caps the total number of admitted non-host tool calls in a single
	// session. Values <= 0 disable the cap.
	MaxNonHostToolCalls int
}

// GateController enforces the four host safety gates across PreToolUse, PostToolUse, and InvokeHostTool.
type GateController struct {
	hooks                          ControlHooks
	quota                          *QuotaTracker
	checkpointEveryRounds          int
	checkpointToolCalls            int
	checkpointInterval             time.Duration
	now                            func() time.Time
	writablePaths                  []string
	onActivity                     func()
	lockedPhaseActive              bool
	policy                         SessionPolicy
	toolNames                      ProtocolToolNames
	handoffPolicy                  HandoffPolicy
	handoffPolicyExplicit          bool
	lockedPhasePolicy              *LockedPhasePolicy
	readOnlyCheckpointRoleOverride bool
	readOnlyCheckpointRole         bool
	noChangeGuidanceNote           string
	onEvent                        func(runtime.Event)
	boardHooks                     BoardMessageHooks
	suppressHumanBoardGate         bool
	pauseRequested                 func() bool
	sessionRole                    string
	permissionMode                 string
	readOnlyBudgetExempt           bool
	exemptProtocolTools            map[string]struct{}
	forbiddenControlDirs           []string
	noChangeSoftThreshold          int
	noChangeHardThreshold          int
	workspaceProbe                 WorkspaceProbe
	readBucket                     *CappedReadOnlyBucket
	readDedup                      *SnapshotReadDedup
	governor                       *ContextGovernor
	factLedger                     *ExecutionFactLedger
	preemptCh                      chan TurnPreemptReason
	turnGate                       *turnGateAdapter

	mu                             sync.Mutex
	activeHostTools                int
	hostIdleCh                     chan struct{}
	toolsIdleCh                    chan struct{}
	toolsIdle                      bool
	lastActivityUnixNano           int64
	mustPauseForHuman              bool
	checkpointPending              bool
	roundsSinceCheckpoint          int
	businessToolsSinceCheckpoint   int
	lastCheckpointAt               time.Time
	consecutiveRemediableFailures  int
	remediationGraceRemaining      int
	remediationExhausted           bool
	consecutiveNoChangeCheckpoints int
	lastCheckpointCommitSHA        string
	settledReadCalls               map[string]struct{}
	pendingPostCompletions         map[string]*pendingPostCompletion
	nextPostCompletionSeq          uint64
	nextWorkspaceProbeSeq          uint64
	lastWorkspaceProbeSeq          uint64
	lastWorkspaceDigest            string
	lastChangedFiles               []string
	factMutationEpoch              uint64
	pendingAdvisoryContext         string
	pendingCompactionRecovery      bool
	pendingCompactionFactBlock     string
	pendingCompactionDiaryBlock    string
	supportsPostToolContext        bool
	denyFeedbackMode               runtime.DenyFeedbackMode
	postCommitStallSoftThreshold   int
	postCommitStallHardThreshold   int
	handoffDraining                bool
	handoffPreemptSignaled         bool
	handoffCheckpointDelayElapsed  bool
	turnSeq                        uint64
	turnActive                     bool
	roundComplete                  bool
	unrepliedHumanMessages         int
	hasOutcome                     bool
	outcome                        PhaseOutcome
	diaries                        []DiaryInput
	recentDiaries                  []CheckpointDiary
	recentDiarySeq                 uint64
	scrub                          func(string) string
	handoffPayload                 any
	maxNonHostToolCalls            int
	nonHostToolCalls               int

	turnBusinessTools    int
	turnCheckpointCalls  int
	turnRejectedHandoffs int

	// settlingNonHost tracks non-host PostToolUseContext callbacks from reservation
	// release through workspace probing and fact-ledger/budget settlement. These
	// callbacks remain active work for idle and forced-handoff barriers.
	settlingNonHost int
	// pendingTurnInterjections holds every mid-turn interjection for fresh-session
	// recovery context. deferredInterjections is the subset withheld from hook
	// AdditionalContext and delivered in the next turn prompt.
	pendingTurnInterjections []HumanInterjection
	deferredInterjections    []HumanInterjection
	// fallbackQuota tracks call IDs released this turn by the event fallback
	// that had reserved quota. When the definitive PostToolUse(Succeeded=false)
	// arrives afterwards (the reservation is already gone), the quota rollback
	// is still applied exactly once. Aliases share one entry so a mismatched
	// harness call id cannot trigger a second rollback.
	fallbackQuotaByCall map[string]*fallbackQuotaReservation
}

// fallbackQuotaReservation records the one quota refund owed for a released
// reservation, no matter how many aliases report the same terminal outcome.
type fallbackQuotaReservation struct {
	toolName   string
	keys       []string
	rolledBack bool
}

func resolveGateDefaults(cfg GateControllerConfig) (ControlHooks, BoardMessageHooks, func() time.Time) {
	hooks := cfg.Hooks
	if hooks == nil {
		hooks = NoopControlHooks{}
	}
	boardHooks := cfg.BoardHooks
	if boardHooks == nil {
		if resolved, ok := hooks.(BoardMessageHooks); ok {
			boardHooks = resolved
		} else {
			boardHooks = NoopControlHooks{}
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return hooks, boardHooks, now
}

func newClosedSignalChan() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// NewGateController constructs a GateController with closed idle barrier and initialized activity timestamp.
func NewGateController(cfg GateControllerConfig) *GateController {
	hooks, boardHooks, now := resolveGateDefaults(cfg)
	initialNow := now()
	policy, handoffPolicy, handoffExplicit, lockedPhasePolicy, toolNames := resolveGatePolicies(cfg)
	readOnlyCheckpointRole, readOnlyBudgetExempt, readOnlySession, readBucket := newGateReadOnlyState(cfg, policy)
	readBucket.SetToolNames(toolNames)
	softThreshold, hardThreshold := resolveNoChangeThresholds(cfg.NoChangeCheckpointSoftThreshold, cfg.NoChangeCheckpointHardThreshold)
	postCommitSoft, postCommitHard := resolvePostCommitStallThresholds(cfg.PostCommitStallSoftThreshold, cfg.PostCommitStallHardThreshold)
	controller := &GateController{
		scrub:                          cfg.Scrub,
		hooks:                          hooks,
		quota:                          cfg.Quota,
		checkpointEveryRounds:          cfg.CheckpointEveryRounds,
		checkpointToolCalls:            cfg.CheckpointToolCalls,
		checkpointInterval:             cfg.CheckpointInterval,
		now:                            now,
		writablePaths:                  slices.Clone(cfg.WritablePaths),
		onActivity:                     cfg.OnActivity,
		lockedPhaseActive:              lockedPhasePolicy != nil,
		policy:                         policy,
		toolNames:                      toolNames,
		handoffPolicy:                  handoffPolicy,
		handoffPolicyExplicit:          handoffExplicit,
		lockedPhasePolicy:              lockedPhasePolicy,
		readOnlyCheckpointRoleOverride: cfg.ReadOnlyCheckpointRole,
		readOnlyCheckpointRole:         readOnlyCheckpointRole,
		noChangeGuidanceNote:           resolveNoChangeGuidanceNote(cfg.NoChangeGuidanceNote, policy),
		onEvent:                        cfg.OnEvent,
		boardHooks:                     boardHooks,
		hostIdleCh:                     newClosedSignalChan(),
		toolsIdleCh:                    newClosedSignalChan(),
		toolsIdle:                      true,
		lastActivityUnixNano:           initialNow.UnixNano(),
		lastCheckpointAt:               initialNow,
		unrepliedHumanMessages:         cfg.InitialUnrepliedHumanCount,
		suppressHumanBoardGate:         cfg.SuppressHumanBoardGate,
		pauseRequested:                 cfg.PauseRequested,
		sessionRole:                    cfg.SessionRole,
		permissionMode:                 cfg.PermissionMode,
		readOnlyBudgetExempt:           readOnlyBudgetExempt,
		exemptProtocolTools:            normalizeToolSet(policy.ExemptProtocolTools),
		forbiddenControlDirs:           normalizeForbiddenControlDirs(cfg.ForbiddenControlDirs),
		maxNonHostToolCalls:            cfg.MaxNonHostToolCalls,
		noChangeSoftThreshold:          softThreshold,
		noChangeHardThreshold:          hardThreshold,
		workspaceProbe:                 cfg.WorkspaceProbe,
		readBucket:                     readBucket,
		readDedup:                      &SnapshotReadDedup{},
		governor:                       newGateContextGovernor(handoffPolicy, readOnlySession),
		factLedger:                     NewExecutionFactLedger(),
		preemptCh:                      make(chan TurnPreemptReason, 4),
		turnGate: newTurnGateAdapter(turnGateAdapterConfig{
			BuiltinTools:     cfg.BuiltinTools,
			ProtocolVersion:  cfg.ProtocolVersion,
			ReadOnly:         readOnlySession,
			ReadOnlyExecMode: cfg.ReadOnlyExecMode,
			FlushHook:        cfg.FlushHook,
		}),
		fallbackQuotaByCall:          make(map[string]*fallbackQuotaReservation),
		settledReadCalls:             make(map[string]struct{}),
		pendingPostCompletions:       make(map[string]*pendingPostCompletion),
		supportsPostToolContext:      cfg.SupportsPostToolContext,
		denyFeedbackMode:             cfg.DenyFeedbackMode,
		postCommitStallSoftThreshold: postCommitSoft,
		postCommitStallHardThreshold: postCommitHard,
	}
	if !readOnlyCheckpointRole {
		controller.recentDiaries, controller.recentDiarySeq = seedRecentDiaryWindow(cfg.InitialRecentDiaries)
	}
	return controller
}

func resolveGatePolicies(cfg GateControllerConfig) (
	policy SessionPolicy,
	handoffPolicy HandoffPolicy,
	handoffExplicit bool,
	lockedPhasePolicy *LockedPhasePolicy,
	toolNames ProtocolToolNames,
) {
	policy = cfg.Policy.Resolve()
	if len(cfg.ExemptProtocolTools) > 0 {
		policy.ExemptProtocolTools = append(append([]string(nil), policy.ExemptProtocolTools...), cfg.ExemptProtocolTools...)
	}
	handoffPolicy = policy.HandoffFor(cfg.SessionRole)
	handoffExplicit = handoffPolicyIsExplicit(cfg.HandoffPolicy)
	if handoffExplicit {
		handoffPolicy = resolveHandoffPolicy(&cfg.HandoffPolicy)
	}
	lockedPhasePolicy = cfg.LockedPhasePolicy.Clone()
	if lockedPhasePolicy == nil {
		lockedPhasePolicy = policy.LockedPhasePolicy()
	}
	toolNames = cfg.ToolNames.WithDefaults()
	return policy, handoffPolicy, handoffExplicit, lockedPhasePolicy, toolNames
}

// ToolNames returns the normalized protocol tool names for this controller.
func (g *GateController) ToolNames() ProtocolToolNames {
	if g == nil {
		return DefaultProtocolToolNames()
	}
	return g.toolNames.WithDefaults()
}

func newGateReadOnlyState(
	cfg GateControllerConfig,
	policy SessionPolicy,
) (readOnlyCheckpointRole, readOnlyBudgetExempt, readOnlySession bool, readBucket *CappedReadOnlyBucket) {
	readOnlyCheckpointRole = cfg.ReadOnlyCheckpointRole || policy.IsReadOnlyRole(cfg.SessionRole)
	readOnlyBudgetExempt = cfg.ReadOnlyBudgetExempt
	readOnlySession = cfg.ReadOnlyCheckpointRole || IsExemptSession(cfg.PermissionMode, readOnlyBudgetExempt)
	readBucket = NewCappedReadOnlyBucketWithPolicy(cfg.ReadOnlyCallCap, policy, cfg.SessionRole, cfg.PermissionMode)
	readBucket.SetExemptSession(readOnlySession)
	readBucket.SetExemptProtocolTools(policy.ExemptProtocolTools)
	return readOnlyCheckpointRole, readOnlyBudgetExempt, readOnlySession, readBucket
}

// SetLockedPhaseActive enables or disables the strict locked-phase tool lock.
func (g *GateController) SetLockedPhaseActive(enabled bool) {
	g.mu.Lock()
	g.lockedPhaseActive = enabled
	g.mu.Unlock()
}

// LockedPhaseActive reports whether the locked-phase tool restriction is active.
func (g *GateController) LockedPhaseActive() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lockedPhaseActive
}

// SetSessionRole updates the role used by read-only watchdog exemptions.
func (g *GateController) SetSessionRole(role string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.sessionRole = role
	if g.readBucket != nil {
		g.readBucket.SetSessionContext(role, g.permissionMode)
	}
	g.syncReadOnlyCheckpointRoleLocked()
	g.mu.Unlock()
}

// IsReadOnlyCheckpointRole reports whether this controller is a read-only checkpoint role.
func (g *GateController) IsReadOnlyCheckpointRole() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.readOnlyCheckpointRole
}

// SetReadOnlyCheckpointRole switches read-only checkpoint-role behavior, clearing
// recent checkpoint diaries and updating governor and turn-gate read-only policy.
func (g *GateController) SetReadOnlyCheckpointRole(readOnly bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	changed := g.readOnlyCheckpointRoleOverride != readOnly
	g.readOnlyCheckpointRoleOverride = readOnly
	if changed && g.readDedup != nil {
		g.readDedup.Reset()
	}
	g.syncReadOnlyCheckpointRoleLocked()
	g.mu.Unlock()
}

func (g *GateController) syncReadOnlyCheckpointRoleLocked() {
	readOnly := g.readOnlyCheckpointRoleOverride || g.policy.IsReadOnlyRole(g.sessionRole)
	g.readOnlyCheckpointRole = readOnly
	if readOnly {
		g.recentDiaries = nil
	}
	readOnlySession := g.readOnlyCheckpointRoleOverride || IsExemptSession(g.permissionMode, g.readOnlyBudgetExempt)
	if g.readBucket != nil {
		g.readBucket.SetExemptSession(readOnlySession)
	}
	if g.governor != nil {
		handoff := g.resolvedHandoffPolicyLocked()
		g.governor.SetExemptReadOnly(handoff.ExemptsReadOnlyRoles() && readOnlySession)
		g.governor.SetMaxHandoffRotations(handoff.MaxRotations)
	}
	if g.turnGate != nil {
		g.turnGate.setReadOnly(readOnlySession)
	}
}

// ForbiddenControlDirs returns the workspace-relative control directories rejected in decision
// writable-path grants.
func (g *GateController) ForbiddenControlDirs() []string {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.forbiddenControlDirs...)
}

// StructuredHandoffOnly reports whether the active handoff policy uses a dedicated
// structured handoff tool instead of generic model-initiated checkpoints.
func (g *GateController) StructuredHandoffOnly() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.resolvedHandoffPolicyLocked().StructuredHandoffOnly
}

func handoffPolicyIsExplicit(policy HandoffPolicy) bool {
	return policy.StructuredHandoffOnly || policy.MaxRotations != 0 ||
		strings.TrimSpace(policy.DrainingAdvisory) != "" ||
		strings.TrimSpace(policy.TurnPromptGuidance) != "" ||
		strings.TrimSpace(policy.ReadOnlyDenyReason) != "" ||
		strings.TrimSpace(policy.GraceExhaustedDenyReason) != "" ||
		strings.TrimSpace(policy.CheckpointReadyDenyReason) != "" ||
		len(policy.ExemptTools) != 0
}

func resolveNoChangeGuidanceNote(note string, policy SessionPolicy) string {
	if trimmed := strings.TrimSpace(note); trimmed != "" {
		return trimmed
	}
	return policy.NoChangeNote()
}

func newGateContextGovernor(handoff HandoffPolicy, readOnlySession bool) *ContextGovernor {
	governor := NewContextGovernor()
	governor.SetMaxHandoffRotations(handoff.MaxRotations)
	governor.SetExemptReadOnly(handoff.ExemptsReadOnlyRoles() && readOnlySession)
	return governor
}

func (g *GateController) resolvedHandoffPolicyLocked() HandoffPolicy {
	if g.handoffPolicyExplicit {
		return g.handoffPolicy
	}
	return g.policy.HandoffFor(g.sessionRole)
}

func (g *GateController) handoffDrainingAdvisoryLocked() string {
	return g.resolvedHandoffPolicyLocked().DrainingAdvisory
}

// RecordHandoffPayload stores an opaque domain handoff payload until the next rotation.
func (g *GateController) RecordHandoffPayload(payload any) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.handoffPayload = payload
}

// ConsumeHandoffPayload returns and clears the pending domain handoff payload.
func (g *GateController) ConsumeHandoffPayload() (any, bool) {
	if g == nil {
		return nil, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.handoffPayload == nil {
		return nil, false
	}
	payload := g.handoffPayload
	g.handoffPayload = nil
	return payload, true
}

// ScrubText applies the configured secret scrubber to text, returning text unchanged when no
// scrubber is configured.
func (g *GateController) ScrubText(text string) string {
	if g == nil {
		return text
	}
	g.mu.Lock()
	scrub := g.scrub
	g.mu.Unlock()
	if scrub == nil {
		return text
	}
	return scrub(text)
}

// SetNoChangeGuidanceNote sets guidance appended to no-change watchdog prompts.
func (g *GateController) SetNoChangeGuidanceNote(note string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.noChangeGuidanceNote = strings.TrimSpace(note)
	g.mu.Unlock()
}

// SetNoChangeExtraGuidance is a deprecated alias for SetNoChangeGuidanceNote.
func (g *GateController) SetNoChangeExtraGuidance(extra string) {
	g.SetNoChangeGuidanceNote(extra)
}

// ConsecutiveNoChangeCheckpoints returns the current consecutive no-change checkpoint count.
func (g *GateController) ConsecutiveNoChangeCheckpoints() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.consecutiveNoChangeCheckpoints
}

// TouchActivity refreshes the activity timestamp and triggers optional watchdog heartbeat callback.
func (g *GateController) TouchActivity() {
	g.mu.Lock()
	g.lastActivityUnixNano = g.now().UnixNano()
	cb := g.onActivity
	g.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// EmitToolOutput forwards one live chunk of a custom tool's stdio to the session event stream and
// refreshes the stall watchdog, so a long-running tool that keeps printing is never declared stalled.
func (g *GateController) EmitToolOutput(callID, toolName, text string) {
	if g == nil || text == "" {
		return
	}
	g.TouchActivity()
	g.mu.Lock()
	cb := g.onEvent
	g.mu.Unlock()
	if cb == nil {
		return
	}
	cb(runtime.Event{
		TimestampUnixNano: g.now().UnixNano(),
		Kind:              runtime.EventToolShellOutput,
		ToolCallID:        callID,
		ToolName:          toolName,
		Text:              text,
	})
}

// LastActivity returns the latest recorded tool or session activity timestamp.
func (g *GateController) LastActivity() time.Time {
	g.mu.Lock()
	ns := g.lastActivityUnixNano
	g.mu.Unlock()
	return time.Unix(0, ns)
}

// ActiveHostToolCalls returns the current number of in-flight host tool invocations.
func (g *GateController) ActiveHostToolCalls() int {
	g.mu.Lock()
	n := g.activeHostTools
	g.mu.Unlock()
	return n
}

// ActiveToolCalls returns the total number of in-flight host and non-host tool invocations.
func (g *GateController) ActiveToolCalls() int {
	g.mu.Lock()
	n := g.activeHostTools + g.nonHostInFlightLocked()
	g.mu.Unlock()
	return n
}

// IdleCh returns a channel that is closed when ActiveHostToolCalls reaches zero.
func (g *GateController) IdleCh() <-chan struct{} {
	g.mu.Lock()
	ch := g.hostIdleCh
	g.mu.Unlock()
	return ch
}

// WaitForZeroActiveTools blocks until all in-flight host and non-host tool calls have completed or
// ctx is cancelled.
func (g *GateController) WaitForZeroActiveTools(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		g.mu.Lock()
		if g.activeHostTools+g.nonHostInFlightLocked() == 0 {
			g.mu.Unlock()
			return nil
		}
		ch := g.toolsIdleCh
		g.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (g *GateController) nonHostInFlightLocked() int {
	active := 0
	if g.turnGate != nil {
		active = g.turnGate.activeCount()
	}
	return active + g.settlingNonHost
}

// nonHostInFlightExcludingLocked counts in-flight non-host tools other than
// excludeKey. A duplicate PreToolUse for the current call must not consider its
// own reservation as another concurrent tool.
func (g *GateController) nonHostInFlightExcludingLocked(excludeKey string) int {
	active := 0
	if g.turnGate != nil {
		active = g.turnGate.activeExcluding(excludeKey)
	}
	return active + g.settlingNonHost
}

func (g *GateController) enterHostToolCallLocked() {
	if g.activeHostTools == 0 {
		g.hostIdleCh = make(chan struct{})
	}
	g.activeHostTools++
	g.syncToolsIdleLocked()
	g.lastActivityUnixNano = g.now().UnixNano()
}

func (g *GateController) leaveHostToolCallLocked() {
	if g.activeHostTools <= 0 {
		return
	}
	g.activeHostTools--
	g.lastActivityUnixNano = g.now().UnixNano()
	if g.activeHostTools == 0 {
		close(g.hostIdleCh)
	}
	g.syncToolsIdleLocked()
}

func (g *GateController) syncToolsIdleLocked() {
	idle := g.activeHostTools == 0 && g.nonHostInFlightLocked() == 0
	if idle && !g.toolsIdle {
		close(g.toolsIdleCh)
		g.toolsIdle = true
		return
	}
	if !idle && g.toolsIdle {
		g.toolsIdleCh = make(chan struct{})
		g.toolsIdle = false
	}
}

// AbortTurnCleanup clears any unclosed non-host tool reservations from an ended or aborted turn
// and rolls back their reserved quotas when turnFailed is true.
func (g *GateController) AbortTurnCleanup(turnFailed bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cleanupNonHostLocked(turnFailed)
}

func (g *GateController) cleanupNonHostLocked(rollbackQuota bool) {
	if g.turnGate != nil {
		if rollbackQuota && g.quota != nil {
			for _, slot := range g.turnGate.allSlots() {
				if slot.quotaReserved {
					g.quota.Rollback(slot.toolName)
				}
			}
		}
		g.turnGate.clearSlots()
	}
	if len(g.fallbackQuotaByCall) > 0 {
		clear(g.fallbackQuotaByCall)
	}
	if len(g.settledReadCalls) > 0 {
		clear(g.settledReadCalls)
	}
	if len(g.pendingPostCompletions) > 0 {
		if !rollbackQuota {
			g.flushProvisionalFactReadsLocked()
		}
		g.drainPendingEventAdvisoriesLocked()
		clear(g.pendingPostCompletions)
	}
	g.syncToolsIdleLocked()
}

// BeginTurn resets per-turn counters before issuing a RunTurn.
func (g *GateController) BeginTurn() {
	g.mu.Lock()
	g.turnSeq++
	g.turnActive = true
	g.turnBusinessTools = 0
	g.turnCheckpointCalls = 0
	g.turnRejectedHandoffs = 0
	if g.governor != nil {
		g.governor.ResetTurnBlindDenies()
	}
	if g.turnGate != nil {
		g.turnGate.resetTurnDenials()
	}
	g.lastActivityUnixNano = g.now().UnixNano()
	g.mu.Unlock()
	g.drainPreemptCh()
}

// FinishTurnWatch fences asynchronous preemption timers once RunTurn has returned. Any pending
// handoff or blind-feedback state must be handled explicitly at the completed-turn boundary.
func (g *GateController) FinishTurnWatch() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.turnActive = false
	g.mu.Unlock()
	g.drainPreemptCh()
}

// EndTurn finalizes round accounting after a RunTurn returns.
func (g *GateController) EndTurn() TurnAccounting {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cleanupNonHostLocked(false)
	acc := TurnAccounting{
		BusinessToolCalls:     g.turnBusinessTools,
		CheckpointCalls:       g.turnCheckpointCalls,
		RejectedHandoffs:      g.turnRejectedHandoffs,
		DeferredInterjections: slices.Clone(g.deferredInterjections),
	}
	g.pendingTurnInterjections = nil
	g.deferredInterjections = nil
	if !g.roundComplete && g.turnBusinessTools > 0 {
		g.roundsSinceCheckpoint++
		if g.usesLegacyRoundThresholdLocked() && g.roundsSinceCheckpoint >= g.checkpointEveryRounds {
			g.checkpointPending = true
		}
	}
	g.checkCheckpointDueLocked(g.now())
	return acc
}

// CheckpointPending reports whether a periodic checkpoint is required before continuing.
func (g *GateController) CheckpointPending() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.checkpointPending
}

// MustPauseForHuman reports whether a WaitForConfirmation human interjection requires pausing.
func (g *GateController) MustPauseForHuman() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.mustPauseForHuman
}

// PauseRequested reports whether the controller asked this session to hand in its work. The puller is
// an immutable field, so this method never takes the gate mutex and stays safe to call while a gate
// holds it.
func (g *GateController) PauseRequested() bool {
	return g.pauseRequested != nil && g.pauseRequested()
}

// RoundComplete reports whether an accepted handoff or termination tool completed the phase.
func (g *GateController) RoundComplete() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.roundComplete
}

// Outcome returns the recorded PhaseOutcome if RoundComplete is true.
func (g *GateController) Outcome() (PhaseOutcome, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.outcome, g.hasOutcome
}

// SetCapabilities applies the Harness capability flags that affect gate feedback behavior.
func (g *GateController) SetCapabilities(caps runtime.Capabilities) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.supportsPostToolContext = caps.SupportsPostToolContext
	g.denyFeedbackMode = caps.DenyFeedbackMode
	g.mu.Unlock()
}

// PreemptCh returns the buffered controlled-preemption channel consumed by the watchdog.
func (g *GateController) PreemptCh() <-chan TurnPreemptReason {
	if g == nil || g.preemptCh == nil {
		return nil
	}
	return g.preemptCh
}

// SessionGeneration reports the current session generation fence.
func (g *GateController) SessionGeneration() uint64 {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.governor == nil {
		return 0
	}
	return g.governor.Generation()
}

// HandoffRotations reports how many active watermark handoffs have been armed.
func (g *GateController) HandoffRotations() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.governor == nil {
		return 0
	}
	return g.governor.HandoffRotations()
}

// HandoffDraining reports whether the active 80% watermark drain is in progress.
func (g *GateController) HandoffDraining() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.handoffDrainingLocked()
}

// AdvanceGeneration increments the session generation fence and clears per-session state.
func (g *GateController) AdvanceGeneration() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.governor != nil {
		g.governor.AdvanceGeneration()
		g.governor.ResetHandoffCycle()
	}
	g.handoffDraining = false
	g.handoffPreemptSignaled = false
	g.handoffCheckpointDelayElapsed = false
	g.removePendingHandoffAdvisoryLocked()
	g.clearPendingCompactionRecoveryLocked()
	g.turnActive = false
	g.mu.Unlock()
	g.drainPreemptCh()
}

// ObserveSessionEvent feeds one session event into the generation-fenced context governor.
// It returns true when a passive-compaction recovery snapshot must be enqueued by the caller.
func (g *GateController) ObserveSessionEvent(gen uint64, ev runtime.Event) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.governor != nil && gen != g.governor.Generation() {
		return false
	}
	if g.observeTurnGateEventLocked(ev) {
		return false
	}
	if ev.SubagentName != "" {
		return false
	}
	if g.governor == nil {
		return false
	}
	switch ev.Kind {
	case runtime.EventContextPressure:
		return g.observeContextPressureLocked(gen, ev.ContextPressure)
	case runtime.EventCompactionCompleted:
		if gen != g.governor.Generation() {
			return false
		}
		should := g.governor.ObserveCompactionCompleted(gen)
		g.handoffDraining = g.governor.HandoffDraining()
		g.handoffPreemptSignaled = false
		g.handoffCheckpointDelayElapsed = false
		g.removePendingHandoffAdvisoryLocked()
		return should
	case runtime.EventAssistantUsage:
		if ev.Usage == nil {
			return false
		}
		curr := ev.Usage.InputTokens + ev.Usage.CacheReadTokens + ev.Usage.CacheWriteTokens
		should := g.governor.ObserveRawInputTokens(gen, curr)
		if should {
			g.handoffDraining = g.governor.HandoffDraining()
		}
		return should
	default:
		return false
	}
}

func (g *GateController) observeTurnGateEventLocked(ev runtime.Event) bool {
	if g.turnGate == nil {
		return false
	}
	switch ev.Kind {
	case runtime.EventToolExecutionStart:
		g.turnGate.observeStreamStart(ev)
	case runtime.EventToolExecutionComplete:
		g.turnGate.observeStreamComplete(ev)
	case runtime.EventModelStepStarted:
		if ev.SubagentName != "" {
			return false
		}
		g.turnGate.observeModelStep(context.Background())
	default:
		return false
	}
	return true
}

func (g *GateController) observeContextPressureLocked(
	gen uint64,
	pressure *runtime.ContextPressure,
) bool {
	if pressure == nil {
		return false
	}
	entered, inferred := g.governor.ObserveContextPressure(gen, *pressure)
	if entered {
		g.handoffDraining = true
		g.handoffPreemptSignaled = false
		g.handoffCheckpointDelayElapsed = false
		g.queuePendingAdvisoryLocked(g.handoffDrainingAdvisoryLocked())
		return false
	}
	if inferred {
		g.handoffDraining = false
		g.handoffPreemptSignaled = false
		g.handoffCheckpointDelayElapsed = false
		g.removePendingHandoffAdvisoryLocked()
		return true
	}
	return false
}

// EnqueueCompactionRecoverySnapshot queues the physical fact ledger and recent diary summary for
// the next tool boundary after a passive compaction. The queued blocks are refreshed from the live
// ledger at atomic delivery time so in-flight edits or verifier settlements are never shadowed by
// a stale snapshot.
func (g *GateController) EnqueueCompactionRecoverySnapshot() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pendingCompactionRecovery = true
	g.refreshPendingCompactionRecoveryLocked()
}

func (g *GateController) refreshPendingCompactionRecoveryLocked() {
	if !g.pendingCompactionRecovery {
		return
	}
	nextFact := ""
	if g.factLedger != nil {
		nextFact = g.factLedger.FormatSnapshot()
	}
	nextDiary := FormatRecentDiarySummary(g.recentDiaryEntriesLocked())
	g.replacePendingAdvisoryPartLocked(g.pendingCompactionFactBlock, nextFact)
	g.replacePendingAdvisoryPartLocked(g.pendingCompactionDiaryBlock, nextDiary)
	g.pendingCompactionFactBlock = nextFact
	g.pendingCompactionDiaryBlock = nextDiary
}

func (g *GateController) clearPendingCompactionRecoveryLocked() {
	if g.pendingCompactionFactBlock != "" {
		g.removePendingAdvisoryLocked(g.pendingCompactionFactBlock)
		g.pendingCompactionFactBlock = ""
	}
	if g.pendingCompactionDiaryBlock != "" {
		g.removePendingAdvisoryLocked(g.pendingCompactionDiaryBlock)
		g.pendingCompactionDiaryBlock = ""
	}
	g.pendingCompactionRecovery = false
}

// FactLedgerSnapshot renders the current physical execution fact snapshot.
func (g *GateController) FactLedgerSnapshot() string {
	if g == nil || g.factLedger == nil {
		return ""
	}
	return g.factLedger.FormatSnapshot()
}

// SampleHandoffWorkspaceSnapshot samples the workspace with expensive handoff details unlocked.
func (g *GateController) SampleHandoffWorkspaceSnapshot(ctx context.Context) WorkspaceSnapshot {
	if g == nil {
		return WorkspaceSnapshot{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	g.mu.Lock()
	probe := g.workspaceProbe
	g.nextWorkspaceProbeSeq++
	seq := g.nextWorkspaceProbeSeq
	g.mu.Unlock()
	if probe == nil {
		return WorkspaceSnapshot{}
	}
	snap, err := probe.Snapshot(ctx, WorkspaceProbeRequest{IncludeHandoffDetails: true})
	if err != nil {
		g.emitEvents([]runtime.Event{{
			Kind:         runtime.EventSessionWarning,
			Text:         fmt.Sprintf("handoff workspace probe failed; continuing without handoff details: %v", err),
			ErrorMessage: err.Error(),
		}})
		return WorkspaceSnapshot{}
	}
	g.recordHandoffSnapshot(seq, snap)
	return snap
}

func (g *GateController) recordHandoffSnapshot(seq uint64, snap WorkspaceSnapshot) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if seq <= g.lastWorkspaceProbeSeq {
		return
	}
	g.lastWorkspaceProbeSeq = seq
	if snap.Digest == "" {
		return
	}
	g.lastWorkspaceDigest = snap.Digest
	if g.factLedger != nil {
		g.factLedger.ObserveSnapshot(g.lastChangedFiles, snap)
	}
	g.lastChangedFiles = append([]string(nil), snap.ChangedFiles...)
}

// OnCheckpointPersisted schedules a controlled context handoff after a draining checkpoint.
func (g *GateController) OnCheckpointPersisted() {
	if g == nil || g.governor == nil {
		return
	}
	g.mu.Lock()
	if !g.handoffDrainingLocked() {
		g.mu.Unlock()
		return
	}
	if !g.governor.MarkHandoffCheckpointReady() {
		g.mu.Unlock()
		return
	}
	g.handoffDraining = true
	g.handoffPreemptSignaled = false
	g.handoffCheckpointDelayElapsed = false
	gen := g.governor.Generation()
	turn := g.turnSeq
	active := g.turnActive
	g.mu.Unlock()
	if !active {
		return
	}
	time.AfterFunc(10*time.Millisecond, func() {
		g.completeCheckpointHandoffDelay(gen, turn)
	})
}

func (g *GateController) completeCheckpointHandoffDelay(gen, turn uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.governor == nil ||
		g.governor.Generation() != gen ||
		!g.governor.HandoffDraining() ||
		!g.governor.HandoffCheckpointReady() {
		return
	}
	g.handoffCheckpointDelayElapsed = true
	if g.roundComplete || g.hasOutcome || g.handoffPreemptSignaled {
		return
	}
	if !g.turnActive || g.turnSeq != turn {
		return
	}
	if g.activeHostTools+g.nonHostInFlightLocked() != 0 {
		return
	}
	g.handoffPreemptSignaled = true
	g.signalPreempt(TurnPreemptContextHandoff)
}

// ForcedLedgerHandoff reports whether the five-call grace expired without a checkpoint.
func (g *GateController) ForcedLedgerHandoff() bool {
	if g == nil || g.governor == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.governor.ForcedLedgerHandoff()
}

// DrainBlindDenyReasons returns the ordered deduplicated blind-deny reasons and clears them.
func (g *GateController) DrainBlindDenyReasons() []string {
	if g == nil || g.governor == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.governor.DrainBlindDenyReasons()
}

func (g *GateController) finishHandoffAfterToolLocked(currentIsHost bool) bool {
	if !g.handoffDrainingLocked() || g.roundComplete || g.hasOutcome || g.governor == nil || g.handoffPreemptSignaled {
		return false
	}
	active := g.activeHostTools + g.nonHostInFlightLocked()
	if currentIsHost {
		if g.activeHostTools <= 0 {
			return false
		}
		active--
	}
	if active != 0 {
		return false
	}
	if g.governor.HandoffCheckpointReady() {
		g.handoffCheckpointDelayElapsed = true
		g.handoffPreemptSignaled = true
		return true
	}
	if g.resolvedHandoffPolicyLocked().StructuredHandoffOnly {
		// Model-initiated rotation never rotates ledger-only before the model has a visible
		// opportunity to call its handoff tool. Grace exhaustion denies ordinary tools, and the
		// next turn prompt repeats the handoff instruction.
		return false
	}
	if g.governor.ForcedLedgerHandoff() {
		g.handoffPreemptSignaled = true
		return true
	}
	if g.governor.MaybeForceLedgerHandoff() {
		g.handoffPreemptSignaled = true
		return true
	}
	return false
}

// PendingTurnPreempt reports a handoff or blind-feedback preemption that became ready after the
// active turn's watchdog stopped, so the completed-turn boundary can honor it before a new turn.
func (g *GateController) PendingTurnPreempt() TurnPreemptReason {
	if g == nil || g.governor == nil {
		return TurnPreemptNone
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.roundComplete || g.hasOutcome {
		return TurnPreemptNone
	}
	forcedLedger := g.governor.ForcedLedgerHandoff() && !g.resolvedHandoffPolicyLocked().StructuredHandoffOnly
	if g.governor.HandoffDraining() &&
		(g.governor.HandoffCheckpointReady() || forcedLedger) {
		return TurnPreemptContextHandoff
	}
	if g.governor.PendingBlindDenyFeedback() {
		return TurnPreemptBlindGateDeny
	}
	return TurnPreemptNone
}

func (g *GateController) handoffDrainingLocked() bool {
	draining := g.handoffDraining
	if g.governor != nil && g.governor.HandoffDraining() {
		draining = true
	}
	return draining
}

// HandoffPromptGuidance returns model-visible handoff instructions for the next turn prompt.
// Turn prompts are honored by every harness (including Codex, which discards context attached to
// allowed tool hooks), so this is the reliable channel to elicit the handoff tool before rotation.
func (g *GateController) HandoffPromptGuidance() string {
	if g == nil || g.governor == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	handoff := g.resolvedHandoffPolicyLocked()
	if !handoff.StructuredHandoffOnly || !g.handoffDrainingLocked() || g.governor.HandoffCheckpointReady() {
		return ""
	}
	guidance := strings.TrimSpace(handoff.TurnPromptGuidance)
	if guidance == "" {
		guidance = strings.TrimSpace(handoff.DrainingAdvisory)
	}
	if guidance == "" {
		return ""
	}
	if g.governor.HandoffGraceRemaining() <= 0 {
		return guidance + "\n" + handoff.GraceExhaustedDenyReason
	}
	return guidance
}

func (g *GateController) signalPreempt(reason TurnPreemptReason) {
	if g == nil || g.preemptCh == nil || reason == TurnPreemptNone {
		return
	}
	select {
	case g.preemptCh <- reason:
	default:
	}
}

func (g *GateController) drainPreemptCh() {
	if g == nil || g.preemptCh == nil {
		return
	}
	for {
		select {
		case <-g.preemptCh:
		default:
			return
		}
	}
}

func (g *GateController) recordBlindDenyLocked(reason string) TurnPreemptReason {
	if g.denyFeedbackMode.EffectiveInline() || g.governor == nil {
		return TurnPreemptNone
	}
	g.governor.RecordBlindDeny(blindDenyKey(reason), reason)
	tokensZero := g.readBucket != nil && g.readBucket.Tokens() == 0
	if g.governor.ShouldPreemptBlind(tokensZero) {
		return TurnPreemptBlindGateDeny
	}
	return TurnPreemptNone
}

func blindDenyKey(reason string) string {
	lower := strings.ToLower(reason)
	switch {
	case strings.Contains(lower, "read-only exploration quota exhausted"):
		return "read_quota"
	case strings.Contains(lower, "handoff") || strings.Contains(lower, "watermark"):
		return "handoff"
	case strings.Contains(lower, "duplicate read"):
		return "dup_read"
	case strings.Contains(lower, "checkpoint"):
		return "checkpoint"
	case strings.Contains(lower, "pause"):
		return "pause"
	default:
		return "gate"
	}
}

// Diaries returns a copy of all DiaryInput entries committed during this session.
func (g *GateController) Diaries() []DiaryInput {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.diaries)
}

// RecentDiaries returns a copy of the bounded latest-two checkpoint diary window. Read-only roles
// always receive nil.
func (g *GateController) RecentDiaries() []CheckpointDiary {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.recentDiaryEntriesLocked()
}

// RecentDiarySummary formats the bounded recent diary window for Work prompts. Read-only roles and
// sessions without diaries receive an empty string.
func (g *GateController) RecentDiarySummary() string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return FormatRecentDiarySummary(g.recentDiaryEntriesLocked())
}

func (g *GateController) recentDiaryEntriesLocked() []CheckpointDiary {
	if g == nil || g.policy.SuppressDiarySummary || g.readOnlyCheckpointRole {
		return nil
	}
	return cloneCheckpointDiaries(g.recentDiaries)
}

// PendingTurnInterjections returns every mid-turn interjection drained during
// the current turn (including deferred ones) so a fresh recovery session can
// replay them in its system prompt.
func (g *GateController) PendingTurnInterjections() []HumanInterjection {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.pendingTurnInterjections)
}

// DrainDeferredInterjections returns and clears interjections that were withheld from hook
// AdditionalContext while another non-host tool was in flight. Pending turn interjections stay
// intact so a later Issue #82 fresh-session recovery can still replay them in its system prompt.
func (g *GateController) DrainDeferredInterjections() []HumanInterjection {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	items := slices.Clone(g.deferredInterjections)
	g.deferredInterjections = nil
	return items
}

// MarkRecoveryInterjectionsDelivered clears the deferred-next-prompt buffer
// once a fresh-session recovery prompt has replayed those interjections, while
// retaining the pending-turn buffer for any further recovery attempt.
func (g *GateController) MarkRecoveryInterjectionsDelivered() {
	g.mu.Lock()
	g.deferredInterjections = nil
	g.mu.Unlock()
}

// DrainTurnInterjections drains human interjections prior to issuing a RunTurn and updates Gate 1 state.
func (g *GateController) DrainTurnInterjections(ctx context.Context) ([]HumanInterjection, error) {
	items, err := g.hooks.DrainInterjections(ctx)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	g.mu.Lock()
	events := g.recordInterjectionsLocked(items)
	g.mu.Unlock()
	g.emitEvents(events)
	return items, nil
}

// recordInterjectionsLocked applies one drained interjection batch to Gate 1 state and the
// unreplied board-message counter, returning the events the caller must emit after unlocking.
// GateController is the single emitter of EventHumanInterjection, so no caller re-emits it.
func (g *GateController) recordInterjectionsLocked(items []HumanInterjection) []runtime.Event {
	if len(items) == 0 {
		return nil
	}
	events := make([]runtime.Event, 0, len(items))
	for _, item := range items {
		if !g.suppressHumanBoardGate {
			if item.WaitForConfirmation {
				g.mustPauseForHuman = true
			}
			g.unrepliedHumanMessages++
		}
		events = append(events, runtime.Event{Kind: runtime.EventHumanInterjection, Text: item.Message})
	}
	return events
}

func (g *GateController) recordMidTurnInterjectionsLocked(items []HumanInterjection, deferred bool) {
	if len(items) == 0 {
		return
	}
	g.pendingTurnInterjections = append(g.pendingTurnInterjections, items...)
	if deferred {
		g.deferredInterjections = append(g.deferredInterjections, items...)
	}
}

// drainPreToolInterjections records and emits interjections drained at a
// non-host pre-tool boundary. It returns no AdditionalContext while another
// non-host tool is in flight, deferring delivery to a safe prompt boundary.
func (g *GateController) drainPreToolInterjections(ctx context.Context, toolCallID string) (string, error) {
	items, err := g.hooks.DrainInterjections(ctx)
	if err != nil {
		return "", err
	}
	g.mu.Lock()
	deferred := g.nonHostInFlightExcludingLocked(correlationKey(toolCallID)) > 0
	events := g.recordInterjectionsLocked(items)
	g.recordMidTurnInterjectionsLocked(items, deferred)
	g.mu.Unlock()
	g.emitEvents(events)
	if deferred {
		return "", nil
	}
	return FormatInterjectionsContext(items, g.ToolNames().PauseForHuman), nil
}

// drainHostToolInterjections records and emits interjections drained by a host
// tool wrapper, keeping them in the tool result and preserving them for recovery.
func (g *GateController) drainHostToolInterjections(ctx context.Context) (string, error) {
	items, err := g.hooks.DrainInterjections(ctx)
	if err != nil {
		return "", err
	}
	g.mu.Lock()
	events := g.recordInterjectionsLocked(items)
	g.recordMidTurnInterjectionsLocked(items, false)
	g.mu.Unlock()
	g.emitEvents(events)
	return FormatInterjectionsContext(items, g.ToolNames().PauseForHuman), nil
}

// emitEvents forwards already-recorded events outside the controller mutex.
func (g *GateController) emitEvents(events []runtime.Event) {
	if len(events) == 0 {
		return
	}
	g.mu.Lock()
	cb := g.onEvent
	g.mu.Unlock()
	if cb == nil {
		return
	}
	for _, ev := range events {
		cb(ev)
	}
}

// PendingHumanBoardMessages reports how many human board messages still await an Agent reply.
func (g *GateController) PendingHumanBoardMessages() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.unrepliedHumanMessages
}

// boardReplyBoundary snapshots how many human board messages the Agent has observed before it starts
// persisting a reply. Only those can be acknowledged by that reply: a message drained while the
// persistence call is in flight arrived after the Agent composed its answer and must stay pending.
func (g *GateController) boardReplyBoundary() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.unrepliedHumanMessages
}

// acceptBoardReply acknowledges up to ack pending human messages, preserving arrivals recorded after
// the reply began. A proactive reply with nothing pending acknowledges nothing.
func (g *GateController) acceptBoardReply(ack int) {
	if ack <= 0 {
		return
	}
	g.mu.Lock()
	if ack >= g.unrepliedHumanMessages {
		g.unrepliedHumanMessages = 0
	} else {
		g.unrepliedHumanMessages -= ack
	}
	g.mu.Unlock()
}

// PreToolUse enforces Gates 1-4 on non-host built-in and MCP tools.
func (g *GateController) PreToolUse(
	ctx context.Context,
	input runtime.PreToolUseInput,
) (out runtime.PreToolUseOutput, err error) {
	g.TouchActivity()
	if g.LockedPhaseActive() {
		return g.preToolLockedPhaseDenial(), nil
	}
	additionalCtx, err := g.drainPreToolInterjections(ctx, input.ToolCallID)
	if err != nil {
		return g.preToolInterjectionFailure(err), nil
	}

	g.mu.Lock()
	preempt := TurnPreemptNone
	defer func() {
		if !out.Allow && err == nil {
			out.DenyReason = g.attachPendingAdvisoryOnDenyLocked(out.DenyReason)
			preempt = g.recordBlindDenyLocked(out.DenyReason)
			out.DenyReason = foldDenyAdditionalContext(out.DenyReason, out.AdditionalContext)
		}
		g.mu.Unlock()
		if preempt != TurnPreemptNone {
			g.signalPreempt(preempt)
		}
	}()

	if output, nextCtx := g.preToolRoundGateLocked(additionalCtx); output != nil {
		return *output, nil
	} else {
		additionalCtx = nextCtx
	}
	var handoffGrace bool
	if output, nextCtx, consume := g.preToolHandoffGateLocked(input, additionalCtx); output != nil {
		return *output, nil
	} else {
		additionalCtx, handoffGrace = nextCtx, consume
	}
	if output, nextCtx := g.preToolRemainingGatesLocked(input, additionalCtx); output != nil {
		return *output, nil
	} else {
		additionalCtx = nextCtx
	}
	var existingSlot *adapterSlot
	var existingMerge bool
	if g.turnGate != nil {
		existingSlot, existingMerge = g.turnGate.preToolExistingSlot(input)
	}
	if !existingMerge && !g.isExemptProtocolToolLocked(input.ToolName) &&
		g.maxNonHostToolCalls > 0 && g.nonHostToolCalls >= g.maxNonHostToolCalls {
		return *g.preToolReadDenyLocked(
			fmt.Sprintf("non-host tool call cap (%d) reached for this session; stop exploring and submit your final verdict/response now", g.maxNonHostToolCalls),
			additionalCtx,
		), nil
	}
	var quotaReserved bool
	if !existingMerge {
		output, reserved := g.reservePreToolQuotaLocked(input, additionalCtx)
		if output != nil {
			return *output, nil
		}
		quotaReserved = reserved
	}
	exemptScratchpad, denyOut := g.preToolReadGuardLocked(input, additionalCtx, existingMerge)
	if denyOut != nil {
		return g.denyPreToolReadObservationLocked(ctx, input, existingMerge, existingSlot, quotaReserved, denyOut), nil
	}
	if handoffGrace && g.governor != nil {
		g.governor.ConsumeHandoffGrace()
	}
	if !existingMerge && !g.isExemptProtocolToolLocked(input.ToolName) {
		g.nonHostToolCalls++
	}
	g.recordAllowedPreToolLocked(ctx, input, quotaReserved, exemptScratchpad)
	additionalCtx = g.consumePendingForAllowLocked(additionalCtx)
	return runtime.PreToolUseOutput{Allow: true, AdditionalContext: additionalCtx}, nil
}

func (g *GateController) denyPreToolReadObservationLocked(
	ctx context.Context,
	input runtime.PreToolUseInput,
	existingMerge bool,
	existingSlot *adapterSlot,
	quotaReserved bool,
	denyOut *runtime.PreToolUseOutput,
) runtime.PreToolUseOutput {
	if g.turnGate != nil {
		g.turnGate.observePreDeny(ctx, input, existingSlot)
	}
	if quotaReserved && g.quota != nil {
		g.quota.Rollback(input.ToolName)
	}
	if existingMerge && g.turnGate != nil {
		if removed := g.turnGate.removeSlotForPreToolDeny(input, existingSlot); removed != nil && removed.quotaReserved && g.quota != nil {
			g.quota.Rollback(removed.toolName)
		}
	}
	return *denyOut
}

// BindModifiedPreToolArguments records a host pre-tool rewrite against the
// admitted TurnGate slot before the decision carrying A' is sent to the plugin.
func (g *GateController) BindModifiedPreToolArguments(
	_ context.Context,
	input runtime.PreToolUseInput,
	modifiedArgumentsJSON []byte,
) {
	if g == nil || g.turnGate == nil || len(modifiedArgumentsJSON) == 0 {
		return
	}
	g.turnGate.BindModifiedPreToolArguments(input, modifiedArgumentsJSON)
}

func foldDenyAdditionalContext(reason, additionalCtx string) string {
	additionalCtx = strings.TrimSpace(additionalCtx)
	if additionalCtx == "" || strings.Contains(reason, additionalCtx) {
		return reason
	}
	return appendContext(reason, additionalCtx)
}

func (g *GateController) preToolInterjectionFailure(err error) runtime.PreToolUseOutput {
	return g.denyPreToolUse(fmt.Sprintf("drain human interjections: %v", err), "")
}

func (g *GateController) denyPreToolUse(reason, additionalCtx string) runtime.PreToolUseOutput {
	g.mu.Lock()
	reason = g.attachPendingAdvisoryOnDenyLocked(reason)
	preempt := g.recordBlindDenyLocked(reason)
	g.mu.Unlock()
	if preempt != TurnPreemptNone {
		g.signalPreempt(preempt)
	}
	return runtime.PreToolUseOutput{
		Allow:             false,
		DenyReason:        reason,
		AdditionalContext: additionalCtx,
	}
}

func (g *GateController) preToolRemainingGatesLocked(
	input runtime.PreToolUseInput,
	additionalCtx string,
) (*runtime.PreToolUseOutput, string) {
	// Gate 2: checkpointPending locks all non-checkpoint tools, except human-escalation tools so a
	// stuck checkpoint can still reach the human operator instead of dead-looping, and except the
	// bounded remediation grace budget granted after a remediable workspace rejection. Gate 2 is
	// pre-empted while a pause is requested: the pause gate below would otherwise deny the very
	// checkpoint tool Gate 2 asks for and the two gates would chase each other.
	g.checkCheckpointDueLocked(g.now())
	if output, ctx := g.preToolCheckpointGateLocked(input, additionalCtx); output != nil {
		return output, ctx
	} else {
		additionalCtx = ctx
	}
	// Gate 2b: a requested pause locks every tool except the pause tool and the human-escalation tools.
	if output, ctx := g.preToolPauseGateLocked(input, additionalCtx); output != nil {
		return output, ctx
	} else {
		additionalCtx = ctx
	}
	// Gate 1: mustPauseForHuman locks mutating tools until the human-pause tool is called.
	if output := g.preToolHumanGateLocked(input, additionalCtx); output != nil {
		return output, additionalCtx
	}
	if output := g.duplicatePreToolOutputLocked(input, additionalCtx); output != nil {
		return output, additionalCtx
	}
	if g.turnGate != nil && g.turnGate.isDeniedCall(input.ToolCallID) {
		g.turnGate.observePreDeny(context.Background(), input, nil)
		return g.preToolReadDenyLocked("tool call was denied by dual-observer read-only policy", additionalCtx), additionalCtx
	}
	return nil, additionalCtx
}

func (g *GateController) preToolHandoffGateLocked(
	input runtime.PreToolUseInput,
	additionalCtx string,
) (*runtime.PreToolUseOutput, string, bool) {
	if !g.handoffDrainingLocked() || g.handoffExemptToolLocked(input.ToolName) {
		return nil, additionalCtx, false
	}
	if g.scratchpadExemptAvailableLocked(input.ToolName) {
		return nil, additionalCtx, false
	}
	if g.governor == nil {
		return nil, additionalCtx, false
	}
	handoff := g.resolvedHandoffPolicyLocked()
	if g.governor.HandoffCheckpointReady() {
		return g.preToolReadDenyLocked(handoff.CheckpointReadyDenyReason, additionalCtx), additionalCtx, false
	}
	if handoff.DeniesReadOnlyWhileDraining() && isHandoffReadOnlyInput(input) {
		return g.preToolReadDenyLocked(handoff.ReadOnlyDenyReason, additionalCtx), additionalCtx, false
	}
	if g.governor.HandoffGraceRemaining() <= 0 {
		return g.preToolReadDenyLocked(handoff.GraceExhaustedDenyReason, additionalCtx), additionalCtx, false
	}
	return nil, additionalCtx, true
}

func isHandoffReadOnlyInput(input runtime.PreToolUseInput) bool {
	if input.Category == runtime.ToolCategoryRead || isReadOnlyBuiltInTool(input.ToolName) {
		return true
	}
	return input.Category == runtime.ToolCategoryExec &&
		ClassifyShellCommand(input.CommandPreview) == ShellCommandPureRead
}

func (g *GateController) duplicatePreToolOutputLocked(
	input runtime.PreToolUseInput,
	additionalCtx string,
) *runtime.PreToolUseOutput {
	key := correlationKey(input.ToolCallID)
	if key == "" || g.turnGate == nil {
		return nil
	}
	slot, exists := g.turnGate.slotFor(key)
	if !exists {
		return nil
	}
	if slot.toolName != input.ToolName {
		return &runtime.PreToolUseOutput{
			Allow:             false,
			DenyReason:        "tool call id is already in flight for a different tool",
			AdditionalContext: additionalCtx,
		}
	}
	g.turnGate.mergeSlotCategory(key, input.Category)
	if deny := g.readOnlyPreToolDenyLocked(input, slot.quotaReserved, additionalCtx); deny != nil {
		g.turnGate.observePreDeny(context.Background(), input, slot)
		if removed, ok := g.turnGate.removeSlotByKey(key); ok && removed.quotaReserved && g.quota != nil {
			g.quota.Rollback(removed.toolName)
		}
		return deny
	}
	return &runtime.PreToolUseOutput{
		Allow:             true,
		AdditionalContext: g.consumePendingForAllowLocked(additionalCtx),
	}
}

// readOnlyPreToolDenyLocked evaluates the graded read-only policy for a tool
// observation. A second observation for an already-admitted call may escalate
// its category (for example HOOK READ -> PERMISSION WRITE) and flip to deny.
func (g *GateController) readOnlyPreToolDenyLocked(
	input runtime.PreToolUseInput,
	existingReservation bool,
	additionalCtx string,
) *runtime.PreToolUseOutput {
	if g.turnGate == nil || !g.turnGate.readOnlyEnabled() {
		return nil
	}
	decision := g.turnGate.evaluateReadOnly(
		input,
		"",
		existingReservation,
		g.PauseRequested(),
		g.mustPauseForHuman,
	)
	if decision.Allowed {
		return nil
	}
	reason := strings.TrimSpace(decision.Reason)
	if reason == "" {
		reason = strings.TrimSpace(decision.Code)
	}
	if reason == "" {
		reason = "denied by read-only policy"
	}
	return g.preToolReadDenyLocked(reason, additionalCtx)
}

func (g *GateController) preToolRoundGateLocked(additionalCtx string) (*runtime.PreToolUseOutput, string) {
	// Gate 3: roundComplete blocks trailing tool calls.
	if !g.roundComplete {
		return nil, additionalCtx
	}
	return &runtime.PreToolUseOutput{
		Allow:             false,
		DenyReason:        "round already complete: finish your final response without calling additional tools",
		AdditionalContext: additionalCtx,
	}, additionalCtx
}

func (g *GateController) preToolCheckpointGateLocked(
	input runtime.PreToolUseInput,
	additionalCtx string,
) (*runtime.PreToolUseOutput, string) {
	if g.PauseRequested() || !g.checkpointPending || input.ToolName == g.ToolNames().Checkpoint || g.isExemptFromCheckpointGateLocked(input.ToolName) {
		return nil, additionalCtx
	}
	allowed, remaining := g.consumeRemediationGraceLocked()
	if !allowed {
		return &runtime.PreToolUseOutput{
			Allow:             false,
			DenyReason:        g.checkpointGateDenialLocked(),
			AdditionalContext: additionalCtx,
		}, additionalCtx
	}
	return nil, appendContext(additionalCtx, g.remediationGraceContextLocked(remaining))
}

func (g *GateController) preToolPauseGateLocked(
	input runtime.PreToolUseInput,
	additionalCtx string,
) (*runtime.PreToolUseOutput, string) {
	if !g.PauseRequested() || input.ToolName == g.ToolNames().Pause || g.isExemptFromCheckpointGateLocked(input.ToolName) {
		return nil, additionalCtx
	}
	allowed, remaining := g.consumeRemediationGraceLocked()
	if !allowed {
		return &runtime.PreToolUseOutput{
			Allow:             false,
			DenyReason:        g.pauseGateDenialLocked(),
			AdditionalContext: additionalCtx,
		}, additionalCtx
	}
	return nil, appendContext(additionalCtx, g.remediationGraceContextLocked(remaining))
}

func (g *GateController) preToolHumanGateLocked(
	input runtime.PreToolUseInput,
	additionalCtx string,
) *runtime.PreToolUseOutput {
	if !g.mustPauseForHuman {
		return nil
	}
	if input.Category == runtime.ToolCategoryRead {
		return nil
	}
	if input.Category == runtime.ToolCategoryUnspecified &&
		isReadOnlyBuiltInTool(input.ToolName) {
		return nil
	}
	if g.scratchpadExemptAvailableLocked(input.ToolName) {
		return nil
	}
	return &runtime.PreToolUseOutput{
		Allow:             false,
		DenyReason:        "human confirmation required: answer the human's question and call " + g.ToolNames().PauseForHuman + " before making changes",
		AdditionalContext: additionalCtx,
	}
}

func (g *GateController) reservePreToolQuotaLocked(
	input runtime.PreToolUseInput,
	additionalCtx string,
) (*runtime.PreToolUseOutput, bool) {
	if g.quota == nil {
		return nil, false
	}
	if err := g.quota.Reserve(input.ToolName); err != nil {
		return &runtime.PreToolUseOutput{
			Allow:             false,
			DenyReason:        err.Error(),
			AdditionalContext: additionalCtx,
		}, false
	}
	_, reserved := g.quota.Remaining(input.ToolName)
	return nil, reserved
}

func (g *GateController) recordAllowedPreToolLocked(
	ctx context.Context,
	input runtime.PreToolUseInput,
	quotaReserved, exemptScratchpad bool,
) {
	if g.turnGate != nil {
		exemptProtocol := g.isExemptProtocolToolLocked(input.ToolName)
		g.turnGate.addPreToolSlot(ctx, input, quotaReserved, exemptScratchpad, exemptProtocol)
	}
	g.syncToolsIdleLocked()
	g.lastActivityUnixNano = g.now().UnixNano()
	g.recordBusinessToolCallLocked()
}

func (g *GateController) scratchpadExemptAvailableLocked(toolName string) bool {
	return g.readBucket != nil && g.readBucket.scratchpadExemptAvailable(toolName)
}

func isFactReadCandidate(input runtime.PreToolUseInput) bool {
	if input.Category == runtime.ToolCategoryRead || isReadOnlyBuiltInTool(input.ToolName) {
		return true
	}
	if input.Category == runtime.ToolCategoryWrite {
		return false
	}
	return ClassifyShellCommand(input.CommandPreview) == ShellCommandPureRead
}

// PostToolUse completes active tool tracking and rolls back quota on tool execution failure.
//
// A harness may report the terminal outcome with an id that differs from the
// pre-tool tool_use_id (for example an app-server item id). When the exact id
// is not reserved, a unique same-tool reservation is released instead so a
// completed tool can never leave a phantom inFlightNonHost entry blocking a
// handoff in the same turn.
func (g *GateController) PostToolUse(_ context.Context, input runtime.PostToolUseInput) error {
	g.TouchActivity()

	g.mu.Lock()
	release := g.releaseNonHostCompletionLocked(input)
	g.syncToolsIdleLocked()
	handoffPreempt := false
	if release.settle {
		if !isEventFallbackPostInput(input) {
			g.recordCompletedFactReadLocked(input, release.meta)
		}
		if !release.meta.exemptScratchpad {
			handoffPreempt = g.finishHandoffAfterToolLocked(false)
		}
	}
	g.mu.Unlock()
	if handoffPreempt {
		g.signalPreempt(TurnPreemptContextHandoff)
	}
	return nil
}

// completionRelease reports the live non-host admission consumed by one terminal tool report.
// settle is true only for the first report completing that admission, so fallback events,
// definitive PostToolUse requests, and mismatched alias IDs charge the read budget exactly once.
type completionRelease struct {
	settle bool
	meta   inFlightReadRecord
	keys   []string
}

func (g *GateController) releaseNonHostCompletionLocked(input runtime.PostToolUseInput) completionRelease {
	key := correlationKey(input.ToolCallID)
	if key != "" {
		if entry, pending := g.fallbackQuotaByCall[key]; pending {
			g.applyFallbackQuotaLocked(key, entry, input.Succeeded)
			return completionRelease{keys: fallbackAliasKeys(key, entry)}
		}
		if _, settled := g.settledReadCalls[key]; settled {
			return completionRelease{keys: []string{key}}
		}
	}
	if g.turnGate != nil {
		if slot := g.turnGate.completeTool(input); slot != nil {
			keys := completionKeys(key, slot.boundIDs)
			if len(keys) > 0 {
				g.markReadSettledLocked(keys)
				g.rememberReleasedQuotaLocked(keys, slot, input.Succeeded)
				return completionRelease{settle: true, meta: slot.meta, keys: keys}
			}
			if g.quota != nil && !input.Succeeded {
				if _, limited := g.quota.Remaining(input.ToolName); limited {
					g.quota.Rollback(input.ToolName)
				}
			}
			return completionRelease{settle: true, meta: slot.meta}
		}
	}
	return completionRelease{}
}

func fallbackAliasKeys(key string, entry *fallbackQuotaReservation) []string {
	if entry != nil && len(entry.keys) > 0 {
		return entry.keys
	}
	return []string{key}
}

func (g *GateController) markReadSettledLocked(keys []string) {
	if len(keys) == 0 {
		return
	}
	if g.settledReadCalls == nil {
		g.settledReadCalls = make(map[string]struct{})
	}
	for _, key := range keys {
		if key != "" {
			g.settledReadCalls[key] = struct{}{}
		}
	}
}

func completionKeys(key string, boundIDs []string) []string {
	keys := make([]string, 0, len(boundIDs)+1)
	if key != "" {
		keys = append(keys, key)
	}
	for _, bound := range boundIDs {
		boundKey := correlationKey(bound)
		if boundKey == "" {
			continue
		}
		duplicate := false
		for _, existing := range keys {
			if existing == boundKey {
				duplicate = true
				break
			}
		}
		if !duplicate {
			keys = append(keys, boundKey)
		}
	}
	return keys
}

func (g *GateController) rememberReleasedQuotaLocked(keys []string, slot *adapterSlot, succeeded bool) {
	if slot == nil || !slot.quotaReserved || len(keys) == 0 {
		return
	}
	if succeeded {
		entry := &fallbackQuotaReservation{
			toolName: slot.toolName,
			keys:     append([]string(nil), keys...),
		}
		for _, key := range keys {
			if key != "" {
				g.fallbackQuotaByCall[key] = entry
			}
		}
		return
	}
	if g.quota != nil {
		g.quota.Rollback(slot.toolName)
	}
}

func (g *GateController) applyFallbackQuotaLocked(key string, entry *fallbackQuotaReservation, succeeded bool) {
	keys := []string{key}
	if entry != nil && len(entry.keys) > 0 {
		keys = entry.keys
	}
	for _, alias := range keys {
		delete(g.fallbackQuotaByCall, alias)
	}
	if entry == nil || succeeded || entry.rolledBack || g.quota == nil {
		return
	}
	entry.rolledBack = true
	g.quota.Rollback(entry.toolName)
}

// gateToolFamily normalizes the names different harnesses use for one logical
// tool so a mismatched terminal id can still be matched to its reservation.
func gateToolFamily(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash", "shell", "powershell", "pwsh", "sh", "cmd",
		"exec_command", "unified_exec", "local_shell", "local_shell_call", "locallshellcall":
		return "shell"
	case "apply_patch", "applypatch", "filechange", "file_change", "patch":
		return "apply_patch"
	case "web_search", "websearch":
		return "web_search"
	default:
		return strings.ToLower(strings.TrimSpace(name))
	}
}

// RegisterHostToolSpec publishes host-tool metadata (category and barrier policy)
// to the turn gate adapter.
func (g *GateController) RegisterHostToolSpec(spec runtime.HostToolSpec) {
	if g == nil || g.turnGate == nil {
		return
	}
	g.turnGate.registerHostToolSpec(spec)
}

// RegisterHostToolSpecs publishes a batch of host-tool metadata records.
func (g *GateController) RegisterHostToolSpecs(specs []runtime.HostToolSpec) {
	for _, spec := range specs {
		g.RegisterHostToolSpec(spec)
	}
}

func (g *GateController) hostRequiresDrain(toolName string, kind HostToolKind) bool {
	if g.turnGate != nil {
		return g.turnGate.hostRequiresDrain(toolName, isHandoffKind(kind))
	}
	return isHandoffKind(kind)
}

func (g *GateController) lockedPhasePolicyLocked() *LockedPhasePolicy {
	if g == nil {
		return nil
	}
	if g.lockedPhasePolicy != nil {
		return g.lockedPhasePolicy
	}
	return g.policy.LockedPhasePolicy()
}

func (g *GateController) lockedPhaseToolLockDenialReasonLocked() string {
	if policy := g.lockedPhasePolicyLocked(); policy != nil {
		return policy.DenyReason()
	}
	return defaultLockedPhaseDenyReason
}

func (g *GateController) lockedPhaseHostToolDenial(toolName string, kind HostToolKind) (string, bool) {
	if g == nil {
		return "", false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.lockedPhaseActive {
		return "", false
	}
	policy := g.lockedPhasePolicyLocked()
	if policy == nil {
		generic := LockedPhasePolicy{}
		if generic.AllowsHostToolKind(toolName, kind) {
			return "", false
		}
		return generic.HostDenyReason(toolName), true
	}
	if policy.AllowsHostToolKind(toolName, kind) {
		return "", false
	}
	return policy.HostDenyReason(toolName), true
}

func (g *GateController) isExemptProtocolToolLocked(toolName string) bool {
	if g == nil {
		return isExemptProtocolTool(toolName)
	}
	return isExemptProtocolToolWithNames(toolName, g.toolNames.WithDefaults()) || toolInSet(toolName, g.exemptProtocolTools)
}

func isProtocolHostToolKind(kind HostToolKind) bool {
	switch kind {
	case HostToolCheckpoint, HostToolHandoff, HostToolCompleteWork, HostToolCustomTerminate,
		HostToolBoardReply, HostToolLockedPhase:
		return true
	default:
		return false
	}
}

// isExemptProtocolHostToolLocked reports whether a host invocation is exempt from protocol
// accounting. Explicitly injected exemptions always apply; implicit neutral protocol names apply
// only to protocol control kinds so ordinary business/read-only tools never inherit exemptions
// from a name collision.
func (g *GateController) isExemptProtocolHostToolLocked(toolName string, kind HostToolKind) bool {
	if g == nil {
		return isProtocolHostToolKind(kind) && isExemptProtocolTool(toolName)
	}
	if toolInSet(toolName, g.exemptProtocolTools) {
		return true
	}
	if !isProtocolHostToolKind(kind) {
		return false
	}
	return isExemptProtocolToolWithNames(toolName, g.toolNames.WithDefaults())
}

func (g *GateController) isPauseHostToolLocked(toolName string, kind HostToolKind) bool {
	return kind == HostToolHandoff && strings.TrimSpace(toolName) == g.ToolNames().Pause
}

// WrapHostTool wraps any host-managed tool (protocol, typed tool, or MCP resource reader)
// with active tool accounting and Gates 1-4.
func (g *GateController) WrapHostTool(toolName string, kind HostToolKind, quotaKey string, handler runtime.ToolHandler) runtime.ToolHandler {
	return g.wrapHostTool(toolName, toolName, kind, quotaKey, handler)
}

// wrapHostTool wraps a host tool while keeping the protocol gate identity (roleName) separate
// from the advertised tool name. Barrier/drain lookup, locked-phase denials, and read accounting
// use the advertised name so a renamed protocol tool follows its own registered drain policy,
// while protocol admission gates use the role identity.
func (g *GateController) wrapHostTool(
	roleName, advertisedName string,
	kind HostToolKind,
	quotaKey string,
	handler runtime.ToolHandler,
) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if reason, denied := g.lockedPhaseHostToolDenial(advertisedName, kind); denied {
			return gateDenyFailure(reason), nil
		}

		g.mu.Lock()
		g.enterHostToolCallLocked()
		g.mu.Unlock()
		if g.onActivity != nil {
			g.onActivity()
		}

		defer func() {
			g.mu.Lock()
			g.leaveHostToolCallLocked()
			handoffPreempt := g.finishHandoffAfterToolLocked(false)
			g.mu.Unlock()
			if handoffPreempt {
				g.signalPreempt(TurnPreemptContextHandoff)
			}
			if g.onActivity != nil {
				g.onActivity()
			}
		}()

		interjectionCtx, err := g.drainHostToolInterjections(ctx)
		if err != nil {
			return gateDenyFailure(fmt.Sprintf("drain human interjections: %v", err)), nil
		}

		requiresDrain := g.hostRequiresDrain(advertisedName, kind)
		if requiresDrain && g.turnGate != nil {
			reclaimed, ack := g.turnGate.flushAndReclaim(ctx)
			g.rollbackReclaimedQuota(reclaimed)
			if !ack {
				g.mu.Lock()
				g.turnRejectedHandoffs++
				g.mu.Unlock()
				out := modelProtocolRejection(appendContext(
					"cannot complete or hand off round: host drain flush was not acknowledged; retain current tool calls and retry after the harness transport recovers",
					interjectionCtx,
				))
				return out, nil
			}
		}
		denial, interjectionCtx, quotaReserved, admitted := g.admitHostToolCall(
			roleName, advertisedName, call.ArgumentsJSON, kind, quotaKey, interjectionCtx, requiresDrain,
		)
		if !admitted {
			g.appendPendingAdvisoryToToolOutput(denial)
			return *denial, nil
		}

		var out runtime.ToolOutput
		var callErr error
		if g.turnGate != nil {
			out, callErr = g.turnGate.executeHostTool(ctx, advertisedName, call, handler)
		} else {
			out, callErr = handler(ctx, call)
		}
		g.finishHostToolCall(
			ctx, advertisedName, call.ArgumentsJSON, kind, quotaKey, quotaReserved, interjectionCtx, &out, callErr,
		)
		return out, callErr
	}
}

func (g *GateController) rollbackReclaimedQuota(reclaimed []*adapterSlot) {
	if g == nil || g.quota == nil {
		return
	}
	for _, slot := range reclaimed {
		if slot != nil && slot.quotaReserved {
			g.quota.Rollback(slot.toolName)
		}
	}
}

func (g *GateController) admitHostToolCall(
	roleName, advertisedName string,
	argsJSON []byte,
	kind HostToolKind,
	quotaKey, interjectionCtx string,
	requiresDrain bool,
) (*runtime.ToolOutput, string, bool, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if out, ctx := g.hostToolRoundGateLocked(interjectionCtx); out != nil {
		return out, ctx, false, false
	} else {
		interjectionCtx = ctx
	}
	handoffOut, handoffCtx, consumeGrace := g.hostToolHandoffGateLocked(advertisedName, kind, interjectionCtx)
	if handoffOut != nil {
		return handoffOut, handoffCtx, false, false
	}
	interjectionCtx = handoffCtx
	// Gate 2 is pre-empted by a requested pause so the pause gate is the only gate that fires.
	g.checkCheckpointDueLocked(g.now())
	if out, ctx := g.hostToolCheckpointGateLocked(roleName, kind, interjectionCtx); out != nil {
		return out, ctx, false, false
	} else {
		interjectionCtx = ctx
	}
	if out, ctx := g.hostToolPauseGateLocked(roleName, kind, interjectionCtx); out != nil {
		return out, ctx, false, false
	} else {
		interjectionCtx = ctx
	}
	if out := g.hostToolHumanGateLocked(roleName, kind, interjectionCtx); out != nil {
		return out, interjectionCtx, false, false
	}
	if out := g.hostToolCompletionGateLocked(kind, requiresDrain, interjectionCtx); out != nil {
		return out, interjectionCtx, false, false
	}
	reserved := false
	if out, quotaReserved := g.reserveHostToolQuotaLocked(quotaKey, interjectionCtx); out != nil {
		return out, interjectionCtx, false, false
	} else {
		reserved = quotaReserved
	}
	if out := g.hostToolReadGuardLocked(advertisedName, argsJSON, kind, interjectionCtx); out != nil {
		if reserved {
			g.quota.Rollback(quotaKey)
		}
		return out, interjectionCtx, false, false
	}
	if consumeGrace && g.governor != nil {
		g.governor.ConsumeHandoffGrace()
	}
	return nil, interjectionCtx, reserved, true
}

func (g *GateController) hostToolHandoffGateLocked(
	toolName string,
	kind HostToolKind,
	interjectionCtx string,
) (*runtime.ToolOutput, string, bool) {
	if !g.handoffDrainingLocked() || g.isHostToolExemptFromHandoffLocked(toolName, kind) {
		return nil, interjectionCtx, false
	}
	if g.governor == nil {
		return nil, interjectionCtx, false
	}
	handoff := g.resolvedHandoffPolicyLocked()
	if g.governor.HandoffCheckpointReady() {
		out := gateDenyFailure(appendContext(handoff.CheckpointReadyDenyReason, interjectionCtx))
		return &out, interjectionCtx, false
	}
	if handoff.DeniesReadOnlyWhileDraining() && kind == HostToolReadOnly {
		out := gateDenyFailure(appendContext(handoff.ReadOnlyDenyReason, interjectionCtx))
		return &out, interjectionCtx, false
	}
	if g.governor.HandoffGraceRemaining() <= 0 {
		out := gateDenyFailure(appendContext(handoff.GraceExhaustedDenyReason, interjectionCtx))
		return &out, interjectionCtx, false
	}
	return nil, interjectionCtx, true
}

func (g *GateController) handoffExemptToolLocked(toolName string) bool {
	return g.resolvedHandoffPolicyLocked().ExemptTool(toolName) || g.isExemptProtocolToolLocked(toolName)
}

func (g *GateController) isHostToolExemptFromHandoffLocked(toolName string, kind HostToolKind) bool {
	if g.resolvedHandoffPolicyLocked().ExemptTool(toolName) || isProtocolHostToolKind(kind) {
		return true
	}
	return g.isExemptProtocolHostToolLocked(toolName, kind)
}

func (g *GateController) hostToolRoundGateLocked(interjectionCtx string) (*runtime.ToolOutput, string) {
	// Gate 3: roundComplete blocks trailing tool calls.
	if !g.roundComplete {
		return nil, interjectionCtx
	}
	out := gateDenyFailure(appendContext("round already complete: finish your final response without calling additional tools", interjectionCtx))
	return &out, interjectionCtx
}

func (g *GateController) hostToolCheckpointGateLocked(
	toolName string,
	kind HostToolKind,
	interjectionCtx string,
) (*runtime.ToolOutput, string) {
	// Gate 2: checkpointPending blocks all host tools except the checkpoint tool, human-escalation tools,
	// and the bounded remediation grace budget. Completion/terminate kinds never consume grace.
	if g.PauseRequested() || !g.checkpointPending || kind == HostToolCheckpoint || g.isExemptFromCheckpointGateHostLocked(toolName, kind) {
		return nil, interjectionCtx
	}
	allowed, remaining := false, 0
	if !isHandoffKind(kind) {
		allowed, remaining = g.consumeRemediationGraceLocked()
	}
	if !allowed {
		out := gateDenyFailure(appendContext(g.checkpointGateDenialLocked(), interjectionCtx))
		return &out, interjectionCtx
	}
	return nil, appendContext(interjectionCtx, g.remediationGraceContextLocked(remaining))
}

func (g *GateController) hostToolPauseGateLocked(
	toolName string,
	kind HostToolKind,
	interjectionCtx string,
) (*runtime.ToolOutput, string) {
	// Gate 2b: a requested pause locks every host tool except the pause tool and human-escalation tools.
	if !g.PauseRequested() || g.isPauseHostToolLocked(toolName, kind) || g.isExemptFromCheckpointGateHostLocked(toolName, kind) {
		return nil, interjectionCtx
	}
	allowed, remaining := false, 0
	if !isHandoffKind(kind) {
		allowed, remaining = g.consumeRemediationGraceLocked()
	}
	if !allowed {
		out := gateDenyFailure(appendContext(g.pauseGateDenialLocked(), interjectionCtx))
		return &out, interjectionCtx
	}
	return nil, appendContext(interjectionCtx, g.remediationGraceContextLocked(remaining))
}

func (g *GateController) hostToolHumanGateLocked(toolName string, kind HostToolKind, interjectionCtx string) *runtime.ToolOutput {
	// Gate 1: mustPauseForHuman locks mutating/completion/decision/escalate tools.
	if !g.mustPauseForHuman || g.isAllowedDuringHumanPauseLocked(toolName, kind) {
		return nil
	}
	out := gateDenyFailure(appendContext("human confirmation required: answer the human's question and call "+g.ToolNames().PauseForHuman+" before making changes", interjectionCtx))
	return &out
}

func (g *GateController) hostToolCompletionGateLocked(kind HostToolKind, requiresDrain bool, interjectionCtx string) *runtime.ToolOutput {
	// Completion and termination stay blocked until every human board message has a reply.
	if isCompletionKind(kind) && g.unrepliedHumanMessages > 0 {
		g.turnRejectedHandoffs++
		out := modelProtocolRejection(appendContext(g.unansweredHumanBoardMessageRejection(), interjectionCtx))
		return &out
	}
	// Barrier host tools wait for a Flush plus zero in-flight non-host calls;
	// non-barrier host tools (pure queries and board replies) never block here.
	if requiresDrain && (g.activeHostTools-1+g.nonHostInFlightLocked()) > 0 {
		g.turnRejectedHandoffs++
		out := modelProtocolRejection(appendContext(
			"cannot complete or hand off round while other tool calls are still in flight; wait for concurrent tools to finish first. If these are abnormal residual counts, finish the current turn without calling any more tools, then retry in the next turn "+g.inFlightDiagnosticLocked(),
			interjectionCtx,
		))
		return &out
	}
	return nil
}

func (g *GateController) inFlightDiagnosticLocked() string {
	var names []string
	if g.turnGate != nil {
		names = g.turnGate.diagnosticToolNames()
	}
	sort.Strings(names)
	return fmt.Sprintf("[active_host=%d, non_host=%s]", g.activeHostTools, strings.Join(names, ","))
}

func (g *GateController) reserveHostToolQuotaLocked(quotaKey, interjectionCtx string) (*runtime.ToolOutput, bool) {
	if quotaKey == "" || g.quota == nil {
		return nil, false
	}
	if err := g.quota.Reserve(quotaKey); err != nil {
		out := gateDenyFailure(appendContext(err.Error(), interjectionCtx))
		return &out, false
	}
	_, reserved := g.quota.Remaining(quotaKey)
	return nil, reserved
}

func (g *GateController) finishHostToolCall(
	ctx context.Context,
	toolName string,
	argsJSON []byte,
	kind HostToolKind,
	quotaKey string,
	quotaReserved bool,
	interjectionCtx string,
	out *runtime.ToolOutput,
	callErr error,
) {
	succeeded := callErr == nil && out.HandlerError == ""
	_, nonProtocol := hostToolReadCategory(kind)
	if nonProtocol && g.isExemptProtocolHostToolLocked(toolName, kind) {
		nonProtocol = false
	}
	var sampled sampledWorkspaceSnapshot
	if nonProtocol {
		sampled = g.sampleWorkspaceSnapshot(ctx)
	}

	g.mu.Lock()
	if !succeeded {
		if quotaReserved && g.quota != nil {
			g.quota.Rollback(quotaKey)
		}
	} else if kind == HostToolBusiness || kind == HostToolReadOnly || kind == HostToolBoardReply {
		g.recordBusinessToolCallLocked()
	}
	advisory := ""
	handoffPreempt := false
	if nonProtocol {
		advisory = g.settleHostReadBudgetLocked(toolName, argsJSON, kind, succeeded, sampled)
	}
	if kind != HostToolCheckpoint {
		handoffPreempt = g.finishHandoffAfterToolLocked(true)
	}
	pending := g.consumePendingAdvisoryLocked()
	g.mu.Unlock()
	if handoffPreempt {
		g.signalPreempt(TurnPreemptContextHandoff)
	}

	if interjectionCtx != "" {
		out.TextResultForLLM = appendContext(out.TextResultForLLM, interjectionCtx)
	}
	advisory = appendContext(advisory, pending)
	if strings.TrimSpace(advisory) != "" {
		out.TextResultForLLM = appendContext(out.TextResultForLLM, advisory)
	}
}

// RecordRejectedHandoff increments the per-turn rejected handoff counter.
func (g *GateController) RecordRejectedHandoff() {
	if g == nil {
		return
	}
	g.recordRejectedHandoff()
}

func (g *GateController) recordRejectedHandoff() {
	g.mu.Lock()
	g.turnRejectedHandoffs++
	g.mu.Unlock()
}

func (g *GateController) completeCheckpoint(diary DiaryInput, result CheckpointResult) checkpointWatchdogReport {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.consecutiveRemediableFailures = 0
	g.remediationGraceRemaining = 0
	g.remediationExhausted = false
	g.resetCheckpointCountersLocked(diary)
	g.updateNoChangeWatchdogLocked(result)
	report := g.noChangeWatchdogReportLocked()
	if report.Guidance != "" {
		if summary := FormatRecentDiarySummary(g.recentDiaryEntriesLocked()); summary != "" {
			report.Guidance = appendPromptSection(report.Guidance, summary)
		}
	}
	return report
}

// resetCheckpointCountersLocked clears the periodic checkpoint accounting after a diary has been
// accepted. It is shared by the periodic checkpoint and the cooperative pause so the two hand-off
// paths cannot drift apart. Callers must hold g.mu.
func (g *GateController) resetCheckpointCountersLocked(diary DiaryInput) {
	g.checkpointPending = false
	g.roundsSinceCheckpoint = 0
	g.businessToolsSinceCheckpoint = 0
	g.lastCheckpointAt = g.now()
	g.turnBusinessTools = 0
	g.turnCheckpointCalls++
	g.diaries = append(g.diaries, diary)
	if g.readOnlyCheckpointRole {
		return
	}
	g.recentDiarySeq++
	g.recentDiaries = append(g.recentDiaries, CheckpointDiaryFromInput(g.recentDiarySeq, diary))
	if len(g.recentDiaries) > DefaultRecentDiaryMaxEntries {
		g.recentDiaries = g.recentDiaries[len(g.recentDiaries)-DefaultRecentDiaryMaxEntries:]
	}
}

// completePause ends the Work session after the Agent answered a controller pause request with
// the pause tool: the accepted diary is treated exactly like a checkpoint, then the phase completes with
// OutcomePaused so the controller regains control and can release the node's slot claim.
func (g *GateController) completePause(diary DiaryInput) {
	g.mu.Lock()
	g.resetCheckpointCountersLocked(diary)
	g.mu.Unlock()
	g.completeRound(PhaseOutcome{
		Status:  OutcomePaused,
		Summary: "paused at controller request",
	})
}

func (g *GateController) usesLegacyRoundThresholdLocked() bool {
	return g.checkpointToolCalls == 0 && g.checkpointInterval == 0 && g.checkpointEveryRounds > 0
}

func (g *GateController) checkCheckpointDueLocked(now time.Time) {
	if g.checkpointToolCalls > 0 && g.businessToolsSinceCheckpoint >= g.checkpointToolCalls {
		g.checkpointPending = true
	}
	if g.checkpointInterval > 0 && now.Sub(g.lastCheckpointAt) >= g.checkpointInterval {
		g.checkpointPending = true
	}
}

func (g *GateController) recordBusinessToolCallLocked() {
	g.turnBusinessTools++
	if g.usesLegacyRoundThresholdLocked() {
		if g.turnBusinessTools > g.checkpointEveryRounds*4 {
			g.checkpointPending = true
		}
		return
	}
	if g.checkpointToolCalls > 0 || g.checkpointInterval > 0 {
		g.businessToolsSinceCheckpoint++
		g.checkCheckpointDueLocked(g.now())
	}
}

// CompleteRound marks the current phase round complete with the given outcome.
func (g *GateController) CompleteRound(outcome PhaseOutcome) {
	if g == nil {
		return
	}
	g.completeRound(outcome)
}

func (g *GateController) completeRound(outcome PhaseOutcome) {
	g.mu.Lock()
	if outcome.Status == OutcomeWaitingHuman {
		g.mustPauseForHuman = false
		g.unrepliedHumanMessages = 0
	}
	g.roundComplete = true
	g.hasOutcome = true
	g.outcome = outcome
	g.mu.Unlock()
}

// isExemptFromCheckpointGateLocked reports whether toolName may run while Gate 2 (checkpointPending) is
// still locking every other tool. The human-decision, pause, escalation, and board-reply tools stay
// callable so an Agent whose checkpoint is stuck on a host-side issue can ask the human operator for
// help immediately instead of dead-looping on the checkpoint tool. Mutating, completion, and terminate
// tools deliberately stay blocked.
func (g *GateController) isExemptFromCheckpointGateLocked(toolName string) bool {
	names := g.ToolNames()
	switch strings.TrimSpace(toolName) {
	case names.RequestDecision, names.PauseForHuman, names.Escalate, names.PostMessage:
		return true
	default:
		return false
	}
}

// isExemptFromCheckpointGateHostLocked qualifies the name-based checkpoint-gate exemptions with
// the explicit host role so ordinary business/read-only host tools never inherit them by name.
func (g *GateController) isExemptFromCheckpointGateHostLocked(toolName string, kind HostToolKind) bool {
	return isProtocolHostToolKind(kind) && g.isExemptFromCheckpointGateLocked(toolName)
}

func isHandoffKind(kind HostToolKind) bool {
	return kind == HostToolHandoff || kind == HostToolCompleteWork || kind == HostToolCustomTerminate
}

func isCompletionKind(kind HostToolKind) bool {
	return kind == HostToolCompleteWork || kind == HostToolCustomTerminate
}

func (g *GateController) isAllowedDuringHumanPauseLocked(toolName string, kind HostToolKind) bool {
	if kind == HostToolCheckpoint || kind == HostToolReadOnly || kind == HostToolBoardReply {
		return true
	}
	if !isProtocolHostToolKind(kind) {
		return false
	}
	names := g.ToolNames()
	return toolName == names.PauseForHuman || toolName == names.Checkpoint ||
		toolName == names.Pause || toolName == names.PostMessage
}

// WrapReadOnlyHostTool wraps a read-only host tool handler under HostToolReadOnly gating.
func (g *GateController) WrapReadOnlyHostTool(toolName string, handler runtime.ToolHandler) runtime.ToolHandler {
	if g == nil {
		return handler
	}
	return g.WrapHostTool(toolName, HostToolReadOnly, "", handler)
}

// IsReadOnlyBuiltInTool reports whether toolName is a built-in, side-effect-free inspection tool
// (file reads, glob, grep, directory listing). Host read-only sidecar sessions (Stage 11) use it as
// a hard allowlist so every other built-in, including Bash and sub-agent tools, is denied.
func IsReadOnlyBuiltInTool(toolName string) bool {
	return isReadOnlyBuiltInTool(toolName)
}

func isReadOnlyBuiltInTool(toolName string) bool {
	// Harnesses disagree on casing for the same built-in tool (Claude Code reports
	// Read/Grep/Glob/LS/NotebookRead, Copilot reports lowercase names), so normalize
	// before matching to avoid locking read-only tools behind Gate 1.
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "view", "view_image", "view_file", "view_file_chunked", "view_file_outline",
		"view_code_item", "view_content_chunk", "read", "read_file", "notebookread", "read_notebook",
		"grep", "grep_search", "glob", "glob_files", "list_dir", "list_directory",
		"search", "search_directory", "find_file", "find_by_name", "ls", "skill_lookup":
		return true
	default:
		return false
	}
}

// correlationKey identifies a non-host tool reservation across PreToolUse and PostToolUse. Only a
// stable harness ToolCallID may be used: the per-RPC HookCallID differs between the pre and post
// hooks (hk-pre-* vs hk-post-*), so keying by it would leak inFlightNonHost forever. Empty IDs fall
// back to the per-tool anonymous counter.
func correlationKey(toolCallID string) string {
	if strings.TrimSpace(toolCallID) != "" {
		return "tc:" + toolCallID
	}
	return ""
}

// FormatInterjectionsContext renders drained human interjections as model-facing context.
// pauseForHumanTool names the tool the model should call to answer a confirmation request;
// an empty name falls back to DefaultProtocolToolNames().PauseForHuman.
func FormatInterjectionsContext(items []HumanInterjection, pauseForHumanTool string) string {
	if len(items) == 0 {
		return ""
	}
	pauseForHumanTool = protocolToolNameOrDefault(pauseForHumanTool, DefaultProtocolToolNames().PauseForHuman)
	header := "[Human Interjection]"
	for _, item := range items {
		if item.Source.EffectiveKind() == CallerKindMCP {
			header = "[Board Interjection]"
			break
		}
	}
	var b strings.Builder
	b.WriteString(header)
	for _, item := range items {
		b.WriteString("\n- ")
		if item.ID != "" {
			fmt.Fprintf(&b, "(%s) ", item.ID)
		}
		b.WriteString(FormatInterjectionForLLM(item))
		if item.WaitForConfirmation {
			b.WriteString(" [WAIT_FOR_CONFIRMATION: answer the human and call " + pauseForHumanTool + "]")
		}
	}
	return b.String()
}

func appendContext(base, extra string) string {
	if extra == "" {
		return base
	}
	if strings.TrimSpace(base) == "" {
		return extra
	}
	return base + "\n\n" + extra
}

func gateDenyFailure(reason string) runtime.ToolOutput {
	return runtime.ToolOutput{
		ResultType:       runtime.HostToolResultFailure,
		TextResultForLLM: reason,
	}
}
