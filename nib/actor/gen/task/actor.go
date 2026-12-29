package task

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"

	"github.com/lonegunmanb/sofa/nib/actor/relay"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// TerminalNotifier observes one committed terminal receipt outside the turn
// lock. It must not fail the committed turn.
type TerminalNotifier func(receipt tasktypes.TerminalReceipt, owner model.OwnerRef)

// ReadinessNotifier observes one committed readiness flip outside the turn
// lock. It must not fail the committed turn.
type ReadinessNotifier func(payload tasktypes.ReadinessChangedPayload)

// JournalNotifier delivers a committed task event to the event journal.
type JournalNotifier func(ctx context.Context, ev tasktypes.PendingEvent) error

// Options configures the generated TaskActor boundaries.
type Options struct {
	ClientProvider        func() daprclient.Client
	ReminderScheduler     actorrt.ReminderScheduler
	Clock                 func() time.Time
	Pinner                tasktypes.ArtifactPinner
	Releaser              tasktypes.ClaimReleaser
	RelayPublisher        relay.Publisher
	TerminalNotifier      TerminalNotifier
	ReadinessNotifier     ReadinessNotifier
	JournalNotifier       JournalNotifier
	HasDaprClient         bool
	SuppressNonDaprOutbox bool
	Fallback              actorrt.FallbackHandler
	BaseContext           func() context.Context
}

// Config is the runtime configuration specialised to this actor's states.
type Config = actorrt.Config[TaskCtrl, TaskDomain]

// taskDeps holds the per-instance boundaries of the generated actor. It lives
// on the hand-written TaskLogic because a spec without Effects generates no fx
// field on the actor struct.
type taskDeps struct {
	actor                 *TaskActor
	reminderScheduler     actorrt.ReminderScheduler
	pinner                tasktypes.ArtifactPinner
	releaser              tasktypes.ClaimReleaser
	clock                 func() time.Time
	baseContext           func() context.Context
	clientProvider        func() daprclient.Client
	releasing             atomic.Bool
	terminalNotifier      TerminalNotifier
	readinessNotifier     ReadinessNotifier
	journalNotifier       JournalNotifier
	drainingJournal       atomic.Bool
	suppressNonDaprOutbox bool
	mirroring             atomic.Bool
	mirrorMu              sync.Mutex
	lastPinnedKey         string
	lastNotifiedKey       string
	lastReleasedKey       string
	pendingPin            tasktypes.ArtifactPin
	hasPendingPin         bool
	stagedReadiness       []tasktypes.ReadinessChangedPayload
	committedReadiness    []tasktypes.ReadinessChangedPayload
}

// TaskLogic is the hand-written decision boundary of the generated actor.
type TaskLogic struct {
	now  func() time.Time
	deps *taskDeps
}

// NewTaskLogicWithClock returns logic with an injected clock for deterministic
// tests.
func NewTaskLogicWithClock(now func() time.Time) *TaskLogic {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &TaskLogic{now: now}
}

func (l *TaskLogic) clock() time.Time {
	if l == nil || l.now == nil {
		return time.Time{}
	}
	return l.now()
}

var _ actor.ReminderCallee = (*TaskActor)(nil)

func (d *taskDeps) ctx() context.Context {
	if d != nil && d.baseContext != nil {
		if ctx := d.baseContext(); ctx != nil {
			return ctx
		}
	}
	return context.Background()
}

// NewTaskActor constructs the generated TaskActor state machine.
func NewTaskActor(opts Options) *TaskActor {
	clock := opts.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	a := &TaskActor{}
	deps := &taskDeps{
		actor:                 a,
		reminderScheduler:     opts.ReminderScheduler,
		pinner:                opts.Pinner,
		releaser:              opts.Releaser,
		clock:                 clock,
		baseContext:           opts.BaseContext,
		clientProvider:        opts.ClientProvider,
		terminalNotifier:      opts.TerminalNotifier,
		readinessNotifier:     opts.ReadinessNotifier,
		journalNotifier:       opts.JournalNotifier,
		suppressNonDaprOutbox: opts.SuppressNonDaprOutbox,
	}
	logic := NewTaskLogicWithClock(clock)
	logic.deps = deps
	a.logic = logic
	a.rt = actorrt.NewRuntime[TaskCtrl, TaskDomain]("", actorrt.Config[TaskCtrl, TaskDomain]{
		ActorType:         ActorType,
		Boundary:          protocol.BoundaryWorkerToActor,
		AckReminderName:   tasktypes.RetryReminderName,
		AckRetryPeriod:    tasktypes.RetryPeriod,
		ActorIDFunc:       a.ID,
		ReminderScheduler: opts.ReminderScheduler,
		RelayPublisher:    opts.RelayPublisher,
		HasDaprClient:     opts.HasDaprClient || opts.ClientProvider != nil,
		Fallback:          opts.Fallback,
		BeforeSave:        deps.beforeSave,
		AfterSaveError:    deps.afterSaveError,
		KeepReminder:      deps.keepReminder,
		AfterCommit:       deps.afterCommit,
		OnLoad: func(ctrl *TaskCtrl, dom *TaskDomain) error {
			if err := normalizeTaskEnvelopeOnLoad(ctrl, dom); err != nil {
				return err
			}
			if deps.journalNotifier != nil {
				seedLegacyJournalOnLoad(dom)
			}
			return nil
		},
		InvariantHook: func(ctrl TaskCtrl, dom TaskDomain) error {
			if err := CheckInvariants(ctrl); err != nil {
				return err
			}
			return logic.VerifyDomainParity(ctrl, dom)
		},
	})
	return a
}

// SetStateManager binds Dapr-backed persistence when a client is available and
// otherwise keeps direct state-manager injection for unit tests.
func (a *TaskActor) SetStateManager(sm actor.StateManagerContext) {
	if deps := a.deps(); deps != nil && deps.clientProvider != nil {
		if c := deps.clientProvider(); c != nil {
			if bound := daprhost.NewActorStateManager(a.Type(), a.ID(), c); bound != nil {
				a.ServerImplBaseCtx.SetStateManager(bound)
				ctx := a.baseContext()
				a.ensureRetryReminder(ctx)
				deps.afterCommit(ctx)
				return
			}
		}
	}
	a.ServerImplBaseCtx.SetStateManager(sm)
	ctx := a.baseContext()
	a.ensureRetryReminder(ctx)
	if deps := a.deps(); deps != nil {
		deps.afterCommit(ctx)
	}
}

func (a *TaskActor) baseContext() context.Context {
	if deps := a.deps(); deps != nil {
		return deps.ctx()
	}
	return context.Background()
}

func (a *TaskActor) deps() *taskDeps {
	if a == nil {
		return nil
	}
	logic, ok := a.logic.(*TaskLogic)
	if !ok || logic == nil {
		return nil
	}
	return logic.deps
}

// ensureRetryReminder re-arms the durable retry timer after activation. The
// original save already registered it write-ahead, so a failure here is not a
// state-safety violation; the next turn retries registration.
func (a *TaskActor) ensureRetryReminder(ctx context.Context) {
	deps := a.deps()
	if deps == nil || deps.reminderScheduler == nil {
		return
	}
	a.turnMu.Lock()
	env, err := a.loadEnvelope(ctx)
	a.turnMu.Unlock()
	if err != nil || !deps.needsRetry(env) {
		return
	}
	_ = deps.registerRetry(ctx)
}

func (d *taskDeps) beforeSave(ctx context.Context, env *actorrt.PersistedEnvelope[TaskCtrl, TaskDomain]) error {
	d.clearPendingPin()
	d.stagePendingReadiness(env)
	if err := d.stageJournalEvents(ctx, env); err != nil {
		return err
	}
	if err := d.materializeOutbox(env); err != nil {
		return err
	}
	if err := d.ensureTerminalPin(ctx, env); err != nil {
		return err
	}
	if !d.needsRetry(*env) {
		return nil
	}
	return d.registerRetry(ctx)
}

func (d *taskDeps) ensureTerminalPin(
	ctx context.Context,
	env *actorrt.PersistedEnvelope[TaskCtrl, TaskDomain],
) error {
	dom := env.Domain
	if d.pinner == nil || dom.Terminal == nil || dom.Terminal.AckedAt != nil || dom.Task == nil {
		return nil
	}
	pin := dom.Task.ArtifactPin
	if pin.Holder == "" {
		return nil
	}
	newTerminal, err := d.isNewTerminal(ctx)
	if err != nil {
		return err
	}
	key := terminalPinKey(pin)
	if !d.markOnce(&d.lastPinnedKey, key) {
		return nil
	}
	if err := d.pinner.PinArtifacts(ctx, pin); err != nil {
		d.clearMarker(&d.lastPinnedKey, key)
		return fmt.Errorf("task actor: pin terminal artifacts: %w", err)
	}
	if newTerminal {
		d.setPendingPin(pin)
	}
	return nil
}

func (d *taskDeps) isNewTerminal(ctx context.Context) (bool, error) {
	if d.actor == nil {
		return true, nil
	}
	prev, err := actorrt.LoadEnvelope[TaskCtrl, TaskDomain](ctx, d.actor.GetStateManager())
	if err != nil {
		return false, fmt.Errorf("task actor: load previous envelope: %w", err)
	}
	return !hasUnackedTerminal(prev.Domain), nil
}

func hasUnackedTerminal(dom TaskDomain) bool {
	return dom.Terminal != nil && dom.Terminal.AckedAt == nil && dom.Task != nil && dom.Task.ArtifactPin.Holder != ""
}

func (d *taskDeps) stagePendingReadiness(env *actorrt.PersistedEnvelope[TaskCtrl, TaskDomain]) {
	var staged []tasktypes.ReadinessChangedPayload
	for _, event := range env.Domain.PendingEvents {
		if event.TargetMethod != taskdomain.ReadinessChangedEventMethod {
			continue
		}
		var payload tasktypes.ReadinessChangedPayload
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			continue
		}
		staged = append(staged, payload)
	}
	d.mirrorMu.Lock()
	if len(d.stagedReadiness) > 0 {
		d.committedReadiness = append(d.committedReadiness, d.stagedReadiness...)
	}
	d.stagedReadiness = staged
	d.mirrorMu.Unlock()
}

func (d *taskDeps) stageJournalEvents(
	ctx context.Context,
	env *actorrt.PersistedEnvelope[TaskCtrl, TaskDomain],
) error {
	// In hosted mode without a journal notifier, leave readiness journal rows
	// in PendingEvents so filterHostedOutboxEvents can retain them for RelayBus
	// settlement without invoking a Dapr actor (the pre-293c hosted contract).
	if d.journalNotifier == nil && d.suppressNonDaprOutbox {
		return nil
	}
	extracted := extractJournalEvents(&env.Domain)
	if d.journalNotifier == nil {
		return nil
	}
	dom := &env.Domain
	if dom.Task == nil && dom.Terminal == nil {
		dom.LastJournalStatus = ""
		dom.LastJournalDecisionID = ""
		dom.LastJournalTerminalKey = ""
	}
	if dom.Task != nil && dom.LastJournalStatus == "" {
		d.seedLegacyJournalFromStore(ctx, dom)
	}
	staged := make([]tasktypes.PendingEvent, 0, len(extracted)+3)
	staged = append(staged, extracted...)
	staged = append(staged, d.diffJournalEvents(dom)...)
	if len(dom.PendingJournalEvents)+len(staged) > tasktypes.MaxPendingOutboxEvents {
		return tasktypes.ErrOutboxBackpressure
	}
	if len(staged) > 0 {
		dom.PendingJournalEvents = append(dom.PendingJournalEvents, staged...)
	}
	return nil
}

func extractJournalEvents(dom *TaskDomain) []tasktypes.PendingEvent {
	if dom == nil || len(dom.PendingEvents) == 0 {
		return nil
	}
	kept := make([]tasktypes.PendingEvent, 0, len(dom.PendingEvents))
	var extracted []tasktypes.PendingEvent
	for _, ev := range dom.PendingEvents {
		if ev.TargetActorType == taskdomain.EventJournalTargetActorType {
			extracted = append(extracted, ev)
			continue
		}
		kept = append(kept, ev)
	}
	dom.PendingEvents = kept
	return extracted
}

func (d *taskDeps) seedLegacyJournalFromStore(ctx context.Context, dom *TaskDomain) {
	if d == nil || d.actor == nil {
		return
	}
	sm := d.actor.GetStateManager()
	if sm == nil {
		return
	}
	prev, err := actorrt.LoadEnvelope[TaskCtrl, TaskDomain](ctx, sm)
	if err != nil || prev.Domain.Task == nil || prev.Domain.LastJournalStatus != "" {
		return
	}
	dom.LastJournalStatus = prev.Domain.Task.Status
	dom.LastJournalDecisionID = prev.Domain.Task.PendingDecisionID
	if prev.Domain.Terminal != nil {
		dom.LastJournalTerminalKey = terminalJournalKey(prev.Domain.Terminal)
	}
}

func seedLegacyJournalOnLoad(dom *TaskDomain) {
	if dom == nil || dom.Task == nil || dom.LastJournalStatus != "" {
		return
	}
	dom.LastJournalStatus = dom.Task.Status
	dom.LastJournalDecisionID = dom.Task.PendingDecisionID
	if dom.Terminal != nil {
		dom.LastJournalTerminalKey = terminalJournalKey(dom.Terminal)
	}
}

func (d *taskDeps) diffJournalEvents(dom *TaskDomain) []tasktypes.PendingEvent {
	prevStatus := dom.LastJournalStatus
	var staged []tasktypes.PendingEvent
	if ev, ok := d.statusChangedEvent(dom); ok {
		staged = append(staged, ev)
	}
	if ev, ok := d.decisionRequestedEvent(dom, prevStatus); ok {
		staged = append(staged, ev)
	}
	if ev, ok := d.terminalEvent(dom); ok {
		staged = append(staged, ev)
	}
	return staged
}

type taskStatusChangedPayload struct {
	TaskID            string           `json:"task_id"`
	Generation        uint64           `json:"generation"`
	Attempt           uint64           `json:"attempt"`
	Owner             model.OwnerRef   `json:"owner"`
	RunID             string           `json:"run_id,omitempty"`
	Service           string           `json:"service,omitempty"`
	PrevStatus        model.TaskStatus `json:"prev_status"`
	Status            model.TaskStatus `json:"status"`
	TerminationReason string           `json:"termination_reason,omitempty"`
	LastAttemptReason string           `json:"last_attempt_reason,omitempty"`
	UpdatedAt         time.Time        `json:"updated_at"`
}

type taskDecisionRequestedPayload struct {
	TaskID      string         `json:"task_id"`
	Generation  uint64         `json:"generation"`
	Attempt     uint64         `json:"attempt"`
	Owner       model.OwnerRef `json:"owner"`
	RunID       string         `json:"run_id,omitempty"`
	Service     string         `json:"service,omitempty"`
	DecisionID  string         `json:"decision_id,omitempty"`
	RequestedAt time.Time      `json:"requested_at"`
}

type taskTerminalPayload struct {
	TaskID     string                     `json:"task_id"`
	Generation uint64                     `json:"generation"`
	Owner      model.OwnerRef             `json:"owner"`
	RunID      string                     `json:"run_id,omitempty"`
	Service    string                     `json:"service,omitempty"`
	Terminal   *tasktypes.TerminalReceipt `json:"terminal"`
}

func (d *taskDeps) statusChangedEvent(dom *TaskDomain) (tasktypes.PendingEvent, bool) {
	rec := dom.Task
	if rec == nil || rec.Status == dom.LastJournalStatus {
		return tasktypes.PendingEvent{}, false
	}
	prevStatus := dom.LastJournalStatus
	dom.NextEventSeq++
	runID, service := "", ""
	if rec.Spec.Run != nil {
		runID, service = rec.Spec.Run.RunID, rec.Spec.Run.Service
	}
	payload, _ := json.Marshal(taskStatusChangedPayload{
		TaskID: rec.TaskID, Generation: rec.Generation, Attempt: rec.Attempt,
		Owner: rec.Spec.Owner, RunID: runID, Service: service, PrevStatus: prevStatus, Status: rec.Status,
		TerminationReason: terminalReason(dom.Terminal), LastAttemptReason: rec.LastAttemptReason,
		UpdatedAt: nonZeroUTC(rec.UpdatedAt, d.clock),
	})
	dom.LastJournalStatus = rec.Status
	return tasktypes.PendingEvent{
		EventID:         fmt.Sprintf("%s/status/%d/%d/%d", rec.TaskID, rec.Generation, rec.Attempt, dom.NextEventSeq),
		Boundary:        string(protocol.BoundaryWorkerToActor),
		TargetActorType: taskdomain.EventJournalTargetActorType,
		TargetActorID:   rec.TaskID,
		TargetMethod:    "task.status_changed",
		Payload:         payload,
		CreatedAt:       nonZeroUTC(rec.UpdatedAt, d.clock),
	}, true
}

func (d *taskDeps) decisionRequestedEvent(dom *TaskDomain, prevStatus model.TaskStatus) (tasktypes.PendingEvent, bool) {
	rec := dom.Task
	if rec == nil || rec.Status != model.TaskStatusWaitingHuman {
		return tasktypes.PendingEvent{}, false
	}
	if rec.PendingDecisionID != "" {
		if rec.PendingDecisionID == dom.LastJournalDecisionID {
			return tasktypes.PendingEvent{}, false
		}
		dom.LastJournalDecisionID = rec.PendingDecisionID
		runID, service := "", ""
		if rec.Spec.Run != nil {
			runID, service = rec.Spec.Run.RunID, rec.Spec.Run.Service
		}
		payload, _ := json.Marshal(taskDecisionRequestedPayload{
			TaskID: rec.TaskID, Generation: rec.Generation, Attempt: rec.Attempt,
			Owner: rec.Spec.Owner, RunID: runID, Service: service, DecisionID: rec.PendingDecisionID,
			RequestedAt: nonZeroUTC(rec.UpdatedAt, d.clock),
		})
		return tasktypes.PendingEvent{
			EventID:         fmt.Sprintf("%s/decision_requested/%d/%s", rec.TaskID, rec.Generation, decisionJournalEventKey(rec.PendingDecisionID)),
			Boundary:        string(protocol.BoundaryWorkerToActor),
			TargetActorType: taskdomain.EventJournalTargetActorType,
			TargetActorID:   rec.TaskID,
			TargetMethod:    "task.decision_requested",
			Payload:         payload,
			CreatedAt:       nonZeroUTC(rec.UpdatedAt, d.clock),
		}, true
	}
	if prevStatus == model.TaskStatusWaitingHuman {
		return tasktypes.PendingEvent{}, false
	}
	runID, service := "", ""
	if rec.Spec.Run != nil {
		runID, service = rec.Spec.Run.RunID, rec.Spec.Run.Service
	}
	payload, _ := json.Marshal(taskDecisionRequestedPayload{
		TaskID: rec.TaskID, Generation: rec.Generation, Attempt: rec.Attempt,
		Owner: rec.Spec.Owner, RunID: runID, Service: service, RequestedAt: nonZeroUTC(rec.UpdatedAt, d.clock),
	})
	return tasktypes.PendingEvent{
		EventID:         fmt.Sprintf("%s/decision_requested/%d/a%d", rec.TaskID, rec.Generation, rec.Attempt),
		Boundary:        string(protocol.BoundaryWorkerToActor),
		TargetActorType: taskdomain.EventJournalTargetActorType,
		TargetActorID:   rec.TaskID,
		TargetMethod:    "task.decision_requested",
		Payload:         payload,
		CreatedAt:       nonZeroUTC(rec.UpdatedAt, d.clock),
	}, true
}

const decisionJournalEscapePrefix = "a~"

// decisionJournalEventKey keeps caller-supplied decision IDs injective with the
// unnamed attempt marker namespace ("a<digits>"). Ordinary IDs remain stable;
// only synthetic-looking IDs and already-escaped IDs receive the escape prefix.
func decisionJournalEventKey(decisionID string) string {
	if isSyntheticDecisionEventKey(decisionID) || strings.HasPrefix(decisionID, decisionJournalEscapePrefix) {
		return decisionJournalEscapePrefix + decisionID
	}
	return decisionID
}

func isSyntheticDecisionEventKey(id string) bool {
	if len(id) < 2 || id[0] != 'a' {
		return false
	}
	for i := 1; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	return true
}

func (d *taskDeps) terminalEvent(dom *TaskDomain) (tasktypes.PendingEvent, bool) {
	if dom.Terminal == nil || dom.Task == nil {
		return tasktypes.PendingEvent{}, false
	}
	termKey := terminalJournalKey(dom.Terminal)
	if termKey == dom.LastJournalTerminalKey {
		return tasktypes.PendingEvent{}, false
	}
	dom.LastJournalTerminalKey = termKey
	runID, service := "", ""
	if dom.Task.Spec.Run != nil {
		runID, service = dom.Task.Spec.Run.RunID, dom.Task.Spec.Run.Service
	}
	payload, _ := json.Marshal(taskTerminalPayload{
		TaskID: dom.Terminal.TaskID, Generation: dom.Terminal.Generation,
		Owner: dom.Task.Spec.Owner, RunID: runID, Service: service, Terminal: dom.Terminal,
	})
	return tasktypes.PendingEvent{
		EventID:         fmt.Sprintf("%s/terminal/%d/%s", dom.Terminal.TaskID, dom.Terminal.Generation, dom.Terminal.Status),
		Boundary:        string(protocol.BoundaryWorkerToActor),
		TargetActorType: taskdomain.EventJournalTargetActorType,
		TargetActorID:   dom.Terminal.TaskID,
		TargetMethod:    "task.terminal",
		Payload:         payload,
		CreatedAt:       nonZeroUTC(dom.Terminal.FinishedAt, d.clock),
	}, true
}

func terminalJournalKey(receipt *tasktypes.TerminalReceipt) string {
	if receipt == nil {
		return ""
	}
	return fmt.Sprintf("%s|%d|%s", receipt.TaskID, receipt.Generation, receipt.Status)
}

func terminalReason(receipt *tasktypes.TerminalReceipt) string {
	if receipt == nil {
		return ""
	}
	return receipt.TerminationReason
}

func nonZeroUTC(ts time.Time, clock func() time.Time) time.Time {
	if !ts.IsZero() {
		return ts.UTC()
	}
	if clock != nil {
		return clock().UTC()
	}
	return time.Now().UTC()
}

func (d *taskDeps) promoteAndDrainReadiness() {
	locked := d.actor != nil && d.actor.turnMu.TryLock()
	d.mirrorMu.Lock()
	if locked && len(d.stagedReadiness) > 0 {
		d.committedReadiness = append(d.committedReadiness, d.stagedReadiness...)
		d.stagedReadiness = nil
	}
	pending := d.committedReadiness
	d.committedReadiness = nil
	d.mirrorMu.Unlock()
	if locked {
		d.actor.turnMu.Unlock()
	}
	if d.readinessNotifier == nil {
		return
	}
	for _, payload := range pending {
		d.readinessNotifier(payload)
	}
}

func (d *taskDeps) afterSaveError(
	ctx context.Context,
	_ *actorrt.PersistedEnvelope[TaskCtrl, TaskDomain],
	_ error,
) {
	d.mirrorMu.Lock()
	hasPending := d.hasPendingPin
	pin := d.pendingPin
	d.pendingPin = tasktypes.ArtifactPin{}
	d.hasPendingPin = false
	d.stagedReadiness = nil
	d.mirrorMu.Unlock()
	if !hasPending || d.pinner == nil || pin.Holder == "" {
		return
	}
	_ = d.pinner.UnpinArtifacts(ctx, pin.Holder)
	d.clearMarker(&d.lastPinnedKey, terminalPinKey(pin))
}

func terminalPinKey(pin tasktypes.ArtifactPin) string {
	return fmt.Sprintf("%s|%d", pin.Holder, pin.Generation)
}

func (d *taskDeps) setPendingPin(pin tasktypes.ArtifactPin) {
	d.mirrorMu.Lock()
	defer d.mirrorMu.Unlock()
	d.pendingPin = pin
	d.hasPendingPin = true
}

func (d *taskDeps) clearPendingPin() {
	d.mirrorMu.Lock()
	defer d.mirrorMu.Unlock()
	d.pendingPin = tasktypes.ArtifactPin{}
	d.hasPendingPin = false
}

func (d *taskDeps) keepReminder(_ TaskCtrl, dom TaskDomain) bool {
	return len(dom.PendingReleases) > 0 || (d.journalNotifier != nil && len(dom.PendingJournalEvents) > 0)
}

func (d *taskDeps) needsRetry(env actorrt.PersistedEnvelope[TaskCtrl, TaskDomain]) bool {
	return len(env.Outbox) > 0 || len(env.Domain.PendingReleases) > 0 ||
		(d.journalNotifier != nil && len(env.Domain.PendingJournalEvents) > 0)
}

func (d *taskDeps) registerRetry(ctx context.Context) error {
	if d == nil || d.reminderScheduler == nil {
		return tasktypes.ErrNoReminderScheduler
	}
	actorID := ""
	if d.actor != nil {
		actorID = d.actor.ID()
	}
	if actorID == "" {
		return tasktypes.ErrNoReminderScheduler
	}
	return d.reminderScheduler.RegisterReminder(
		ctx, ActorType, actorID, tasktypes.RetryReminderName, tasktypes.RetryPeriod, tasktypes.RetryPeriod,
	)
}

// unregisterRetry cancels the durable retry timer. Callers must hold the turn
// lock and only invoke it once both the outbox and the release queue are empty.
func (d *taskDeps) unregisterRetry(ctx context.Context) {
	if d == nil || d.reminderScheduler == nil || d.actor == nil {
		return
	}
	actorID := d.actor.ID()
	if actorID == "" {
		return
	}
	_ = d.reminderScheduler.UnregisterReminder(ctx, ActorType, actorID, tasktypes.RetryReminderName)
}

// afterCommit runs outside the turn lock after a committed turn. It attempts
// every durable PendingRelease once; an unconfirmed release stays in state and
// the retry reminder re-drives it on the next turn. The atomic guard makes a
// nested post-commit call from the same actor a no-op.
func (d *taskDeps) afterCommit(ctx context.Context) {
	if d == nil {
		return
	}
	d.promoteAndDrainReadiness()
	if d.actor == nil || d.actor.ID() == "" {
		return
	}
	d.processPendingReleases(ctx)
	d.drainPendingJournalEvents(ctx)
	d.syncTerminalSideEffects(ctx)
}

func (d *taskDeps) processPendingReleases(ctx context.Context) {
	if d.releaser == nil || !d.releasing.CompareAndSwap(false, true) {
		return
	}
	defer d.releasing.Store(false)
	for _, work := range d.actor.pendingReleaseWork(ctx) {
		resp, err := d.releaser.ReleaseClaim(ctx, tasktypes.ReleaseClaimReq{
			LeaseID: work.release.LeaseID, LeaseKey: work.release.LeaseKey,
		})
		if err != nil || !resp.Closed {
			continue
		}
		d.actor.applyClosedRelease(ctx, work)
	}
}

func (d *taskDeps) drainPendingJournalEvents(ctx context.Context) {
	if d == nil || d.journalNotifier == nil || d.actor == nil {
		return
	}
	if !d.drainingJournal.CompareAndSwap(false, true) {
		return
	}
	defer d.drainingJournal.Store(false)
	for {
		work := d.actor.pendingJournalWork(ctx)
		if len(work) == 0 {
			break
		}
		ackedIDs := make([]string, 0, len(work))
		hadErr := false
		for _, ev := range work {
			if err := d.journalNotifier(ctx, ev); err != nil {
				hadErr = true
				break
			}
			ackedIDs = append(ackedIDs, ev.EventID)
		}
		if len(ackedIDs) > 0 {
			if err := d.actor.ackJournalEvents(ctx, ackedIDs); err != nil {
				hadErr = true
			}
		}
		if hadErr {
			break
		}
	}
	d.unregisterRetryIfDrained(ctx)
}

func (d *taskDeps) unregisterRetryIfDrained(ctx context.Context) {
	if d == nil || d.actor == nil || d.actor.ID() == "" {
		return
	}
	d.actor.turnMu.Lock()
	defer d.actor.turnMu.Unlock()
	env, err := d.actor.loadEnvelope(ctx)
	if err != nil {
		return
	}
	if len(env.Outbox) > 0 || len(env.Domain.PendingEvents) > 0 || d.keepReminder(env.Control, env.Domain) {
		return
	}
	d.unregisterRetry(ctx)
}

func (a *TaskActor) pendingJournalWork(ctx context.Context) []tasktypes.PendingEvent {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	env, err := a.loadEnvelope(ctx)
	if err != nil || len(env.Domain.PendingJournalEvents) == 0 {
		return nil
	}
	return append([]tasktypes.PendingEvent(nil), env.Domain.PendingJournalEvents...)
}

func (a *TaskActor) ackJournalEvents(ctx context.Context, ackedIDs []string) error {
	if len(ackedIDs) == 0 {
		return nil
	}
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	sm := a.GetStateManager()
	if sm == nil {
		return nil
	}
	env, err := a.loadEnvelope(ctx)
	if err != nil {
		return err
	}
	if len(env.Domain.PendingJournalEvents) == 0 {
		return nil
	}
	acked := make(map[string]struct{}, len(ackedIDs))
	for _, id := range ackedIDs {
		acked[id] = struct{}{}
	}
	remaining := make([]tasktypes.PendingEvent, 0, len(env.Domain.PendingJournalEvents))
	for _, ev := range env.Domain.PendingJournalEvents {
		if _, ok := acked[ev.EventID]; ok {
			continue
		}
		remaining = append(remaining, ev)
	}
	if len(remaining) == len(env.Domain.PendingJournalEvents) {
		return nil
	}
	env.Domain.PendingJournalEvents = remaining
	return a.saveEnvelope(ctx, sm, env.Control, env.Domain, env.Outbox, env.NextOutboxSeq)
}

func (d *taskDeps) syncTerminalSideEffects(ctx context.Context) {
	if d.pinner == nil && d.terminalNotifier == nil {
		return
	}
	if !d.mirroring.CompareAndSwap(false, true) {
		return
	}
	defer d.mirroring.Store(false)
	env, err := d.actor.loadEnvelopeOutsideTurn(ctx)
	if err != nil || env.Domain.Terminal == nil {
		return
	}
	receipt := *env.Domain.Terminal
	d.mirrorTerminalPin(ctx, env, receipt)
	d.notifyTerminal(receipt, env.Domain.Task)
	d.releaseAdoptedPin(ctx, receipt)
}

func (d *taskDeps) mirrorTerminalPin(
	ctx context.Context,
	env actorrt.PersistedEnvelope[TaskCtrl, TaskDomain],
	receipt tasktypes.TerminalReceipt,
) {
	if d.pinner == nil || receipt.AckedAt != nil || env.Domain.Task == nil {
		return
	}
	pin := env.Domain.Task.ArtifactPin
	if pin.Holder == "" {
		return
	}
	key := terminalPinKey(pin)
	if !d.markOnce(&d.lastPinnedKey, key) {
		return
	}
	if err := d.pinner.PinArtifacts(ctx, pin); err != nil {
		d.clearMarker(&d.lastPinnedKey, key)
		return
	}
}

func (d *taskDeps) notifyTerminal(receipt tasktypes.TerminalReceipt, task *taskdomain.TaskRecord) {
	if d.terminalNotifier == nil {
		return
	}
	key := fmt.Sprintf("%s|%d|%s|%s",
		receipt.TaskID, receipt.Generation, receipt.Status, receipt.FinishedAt.UTC().Format(time.RFC3339Nano))
	if !d.markOnce(&d.lastNotifiedKey, key) {
		return
	}
	var owner model.OwnerRef
	if task != nil {
		owner = task.Spec.Owner
	}
	d.terminalNotifier(receipt, owner)
}

func (d *taskDeps) releaseAdoptedPin(ctx context.Context, receipt tasktypes.TerminalReceipt) {
	if d.pinner == nil || receipt.AckedAt == nil {
		return
	}
	holder := tasktypes.TerminalPinHolder(receipt.TaskID)
	if !d.markOnce(&d.lastReleasedKey, holder) {
		return
	}
	if err := d.pinner.UnpinArtifacts(ctx, holder); err != nil {
		d.clearMarker(&d.lastReleasedKey, holder)
	}
}

func (d *taskDeps) markOnce(slot *string, key string) bool {
	d.mirrorMu.Lock()
	defer d.mirrorMu.Unlock()
	if *slot == key {
		return false
	}
	*slot = key
	return true
}

func (d *taskDeps) clearMarker(slot *string, key string) {
	d.mirrorMu.Lock()
	defer d.mirrorMu.Unlock()
	if *slot == key {
		*slot = ""
	}
}

// pendingReleaseWork captures the owning task identity with each durable
// release obligation so the clear turn can rebuild a complete confirmation.
type pendingReleaseWork struct {
	taskID     string
	generation uint64
	release    tasktypes.PendingRelease
}

func (a *TaskActor) pendingReleaseWork(ctx context.Context) []pendingReleaseWork {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	env, err := a.loadEnvelope(ctx)
	if err != nil || env.Domain.Task == nil || len(env.Domain.PendingReleases) == 0 {
		return nil
	}
	task := env.Domain.Task
	works := make([]pendingReleaseWork, 0, len(env.Domain.PendingReleases))
	for _, release := range env.Domain.PendingReleases {
		works = append(works, pendingReleaseWork{
			taskID: task.TaskID, generation: task.Generation, release: release,
		})
	}
	return works
}

// applyClosedRelease commits one ClosedClaims confirmation. It mirrors the
// generated ConfirmRelease control projection but never calls a public RPC turn,
// so the enclosing outbox flush cannot re-enter delivery.
func (a *TaskActor) applyClosedRelease(ctx context.Context, work pendingReleaseWork) {
	deps := a.deps()
	if deps == nil {
		return
	}
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	sm := a.GetStateManager()
	if sm == nil {
		return
	}
	env, err := a.loadEnvelope(ctx)
	if err != nil {
		return
	}
	dom, cloneErr := actorrt.CloneDomain(env.Domain)
	if cloneErr != nil {
		return
	}
	now := deps.clock()
	verdict, _ := taskdomain.ConfirmRelease(&dom, &tasktypes.ConfirmReleaseReq{
		TaskID: work.taskID, Generation: work.generation,
		LeaseID: work.release.LeaseID, LeaseKey: work.release.LeaseKey,
		Closed: true, ConfirmedAt: now,
	}, now)
	if verdict != taskdomain.ReleaseCleared && verdict != taskdomain.ReleasePaused &&
		verdict != taskdomain.ReleaseRequeued && verdict != taskdomain.ReleaseWaitingHuman {
		return
	}
	ctrl := cloneTaskCtrl(env.Control)
	ctrl.PendingReleases = actorrt.SetRemove(ctrl.PendingReleases, "l1")
	if len(dom.PendingReleases) > 0 {
		// More releases remain unconfirmed; the PAUSING/terminal overlay must
		// keep its pending-release obligation until the registry closes all.
		ctrl.PendingReleases = actorrt.SetInsert(ctrl.PendingReleases, "l1")
	} else {
		projectClosedRelease(&ctrl, dom.Task, verdict)
	}
	if saveErr := a.saveEnvelope(ctx, sm, ctrl, dom, env.Outbox, env.NextOutboxSeq); saveErr != nil {
		return
	}
	saved, loadErr := a.loadEnvelope(ctx)
	if loadErr == nil && len(saved.Outbox) == 0 && len(saved.Domain.PendingEvents) == 0 &&
		!deps.keepReminder(saved.Control, saved.Domain) {
		deps.unregisterRetry(ctx)
	}
}

func closedReleaseStatus(verdict taskdomain.ReleaseVerdict) (string, bool) {
	switch verdict {
	case taskdomain.ReleaseWaitingHuman:
		return "WAITING_HUMAN", true
	case taskdomain.ReleasePaused:
		return "PAUSED", true
	case taskdomain.ReleaseRequeued:
		return "QUEUED", true
	default:
		return "", false
	}
}

func projectClosedRelease(ctrl *TaskCtrl, task *taskdomain.TaskRecord, verdict taskdomain.ReleaseVerdict) {
	if status, ok := closedReleaseStatus(verdict); ok {
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		if ctrl.Status == "PAUSING" {
			ctrl.Status = status
			ctrl.Ready = false
			ctrl.AttemptStarted = false
		}
		if task != nil {
			syncControlDecision(ctrl, task)
		}
		return
	}
	// A human decision can resume the task (domain QUEUED) while the control
	// projection still waits for the previous release to close. The confirmed
	// release removes the last obligation, so project the authoritative domain
	// status instead of leaving a stale PAUSING control that violates
	// Inv_PausingRequiresPendingRelease.
	if verdict == taskdomain.ReleaseCleared && ctrl.Status == "PAUSING" && task != nil &&
		string(task.Status) != "PAUSING" {
		ctrl.Status = string(task.Status)
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		ctrl.Ready = false
		ctrl.AttemptStarted = false
		syncControlDecision(ctrl, task)
	}
}

// normalizeTaskEnvelopeOnLoad migrates pre-upgrade control projections from
// the authoritative persisted domain on load. Older envelopes wrote a synthetic
// "d1" binding without the presence/answered fields, so legacy answered tasks
// could not match the exact persisted decision id on resume.
func normalizeTaskEnvelopeOnLoad(ctrl *TaskCtrl, dom *TaskDomain) error {
	if ctrl == nil || dom == nil {
		return nil
	}
	if dom.Task == nil {
		ctrl.Ready = false
		ctrl.AttemptStarted = false
		ctrl.DepsPending = false
		clearControlDecision(ctrl)
		return nil
	}
	rec := dom.Task
	ctrl.RequeueOnWorkerLoss = rec.Spec.EffectiveRequeueOnWorkerLoss()
	ctrl.Ready = rec.Ready
	ctrl.AttemptStarted = rec.AttemptStarted || rec.Status == model.TaskStatusRunning
	ctrl.DepsPending = rec.Status == model.TaskStatusWaitingDeps
	switch rec.Status {
	case model.TaskStatusWaitingDeps:
		normalizeWaitingDepsOnLoad(ctrl)
	case model.TaskStatusDecisionAnswered:
		normalizeAnsweredOnLoad(ctrl, rec)
	case model.TaskStatusWaitingHuman:
		normalizeWaitingOnLoad(ctrl, rec, dom)
	case model.TaskStatusPausing:
		normalizePausingOnLoad(ctrl, rec)
	case model.TaskStatusPaused:
		normalizePausedOnLoad(ctrl, rec, dom)
	default:
		normalizeDefaultOnLoad(ctrl, rec, dom)
	}
	return nil
}

func normalizeWaitingDepsOnLoad(ctrl *TaskCtrl) {
	ctrl.Status = "WAITING_DEPS"
	ctrl.DepsPending = true
	ctrl.Attempt = 0
	ctrl.LeaseHeld = false
	ctrl.ClaimPending = false
	ctrl.CheckpointSeq = 0
	ctrl.ControlVersion = 0
	ctrl.TerminalStatus = "none"
	ctrl.TerminalAcked = false
	ctrl.ArtifactPinned = false
	ctrl.PendingReleases = nil
	ctrl.RequeueAfterRelease = false
	ctrl.WaitForHumanAfterRelease = false
	ctrl.AttemptStarted = false
	ctrl.Ready = false
	clearControlDecision(ctrl)
}

func normalizeAnsweredOnLoad(ctrl *TaskCtrl, rec *taskdomain.TaskRecord) {
	id := rec.PendingDecisionID
	if id == "" {
		id = "d1"
	}
	ctrl.DecisionID = id
	ctrl.DecisionPresent = true
	ctrl.DecisionAnswered = true
	if len(ctrl.PendingReleases) > 0 {
		ctrl.Status = "PAUSING"
		return
	}
	ctrl.Status = "DECISION_ANSWERED"
}

func normalizeWaitingOnLoad(ctrl *TaskCtrl, rec *taskdomain.TaskRecord, dom *TaskDomain) {
	ctrl.DecisionAnswered = false
	ctrl.RequeueAfterRelease = false
	ctrl.LeaseHeld = false
	ctrl.ClaimPending = false
	if rec.PendingDecisionID != "" {
		ctrl.DecisionID = rec.PendingDecisionID
		ctrl.DecisionPresent = true
	} else {
		ctrl.DecisionID = "none"
		ctrl.DecisionPresent = false
	}
	if len(dom.PendingReleases) > 0 {
		ctrl.Status = "PAUSING"
		ctrl.WaitForHumanAfterRelease = true
		if len(ctrl.PendingReleases) == 0 {
			ctrl.PendingReleases = []string{"l1"}
		}
		return
	}
	ctrl.Status = "WAITING_HUMAN"
	ctrl.WaitForHumanAfterRelease = false
	ctrl.PendingReleases = nil
}

func normalizePausingOnLoad(ctrl *TaskCtrl, rec *taskdomain.TaskRecord) {
	ctrl.Status = "PAUSING"
	ctrl.DecisionAnswered = false
	ctrl.LeaseHeld = false
	ctrl.ClaimPending = false
	if len(ctrl.PendingReleases) == 0 {
		ctrl.PendingReleases = []string{"l1"}
	}
	if !rec.WaitForHumanAfterRelease {
		clearControlDecision(ctrl)
		return
	}
	ctrl.WaitForHumanAfterRelease = true
	if rec.PendingDecisionID != "" {
		ctrl.DecisionID = rec.PendingDecisionID
		ctrl.DecisionPresent = true
		return
	}
	ctrl.DecisionID = "none"
	ctrl.DecisionPresent = false
}

func normalizePausedOnLoad(ctrl *TaskCtrl, rec *taskdomain.TaskRecord, dom *TaskDomain) {
	if rec.PendingDecisionID != "" && len(rec.DecisionAnswer) == 0 {
		rec.PendingDecisionID = ""
		rec.DecisionAnswer = nil
	}
	if len(dom.PendingReleases) > 0 {
		// Keep the authoritative PAUSED domain status: rewriting it to PAUSING
		// on read made GetTask disagree with the committed PauseTask response
		// and rejected a valid resume. Retain the release obligation under a
		// PAUSING control projection until ClosedClaims converges both to PAUSED.
		ctrl.Status = "PAUSING"
		ctrl.PendingReleases = []string{"l1"}
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		ctrl.LeaseHeld = false
		ctrl.ClaimPending = false
		clearControlDecision(ctrl)
		return
	}
	ctrl.Status = "PAUSED"
	ctrl.PendingReleases = nil
	ctrl.RequeueAfterRelease = false
	ctrl.WaitForHumanAfterRelease = false
	if rec.PendingDecisionID != "" {
		ctrl.DecisionID = rec.PendingDecisionID
		ctrl.DecisionPresent = true
		ctrl.DecisionAnswered = true
		return
	}
	clearControlDecision(ctrl)
}

func normalizeDefaultOnLoad(ctrl *TaskCtrl, rec *taskdomain.TaskRecord, dom *TaskDomain) {
	if ctrl.Status == "PAUSING" {
		if rec.Status == model.TaskStatusQueued && (len(ctrl.PendingReleases) > 0 || len(dom.PendingReleases) > 0) {
			ctrl.RequeueAfterRelease = true
			ctrl.WaitForHumanAfterRelease = false
			if len(ctrl.PendingReleases) == 0 {
				ctrl.PendingReleases = []string{"l1"}
			}
		} else {
			ctrl.Status = string(rec.Status)
			ctrl.RequeueAfterRelease = false
			ctrl.WaitForHumanAfterRelease = false
		}
	} else if !rec.Status.IsTerminal() {
		ctrl.Status = string(rec.Status)
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
	}
	clearControlDecision(ctrl)
}

func clearControlDecision(ctrl *TaskCtrl) {
	ctrl.DecisionID = "none"
	ctrl.DecisionPresent = false
	ctrl.DecisionAnswered = false
}

// syncControlDecision projects the domain's concrete pending/answered decision
// binding onto the abstract control fields. The generated control records the
// decision projection from a turn that observed the decision transition; when
// a pending release closes after a decision turn, this keeps the control state
// and the domain state aligned without a second public RPC turn.
func syncControlDecision(ctrl *TaskCtrl, rec *taskdomain.TaskRecord) {
	switch rec.Status {
	case model.TaskStatusDecisionAnswered:
		if rec.PendingDecisionID != "" {
			ctrl.DecisionID = rec.PendingDecisionID
		} else if ctrl.DecisionID == "" || ctrl.DecisionID == "none" {
			ctrl.DecisionID = "d1"
		}
		ctrl.DecisionPresent = true
		ctrl.DecisionAnswered = true
	case model.TaskStatusWaitingHuman:
		if rec.PendingDecisionID != "" {
			ctrl.DecisionID = rec.PendingDecisionID
			ctrl.DecisionPresent = true
		} else {
			ctrl.DecisionID = "none"
			ctrl.DecisionPresent = false
		}
		ctrl.DecisionAnswered = false
	default:
		clearControlDecision(ctrl)
	}
}

// ReminderCall bridges Dapr's durable reminder delivery to the generated
// DispatchReminder router. Dapr may deliver an empty payload, while RetryQueues
// takes no inputs, so default it to an empty JSON object.
func (a *TaskActor) ReminderCall(reminderName string, raw []byte, _, _ string) {
	payload := raw
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	_, _ = a.DispatchReminder(a.baseContext(), reminderName, payload)
}

// materializeOutbox converts staged domain events into the durable outbox of
// the same atomic save. It enforces the cap before any row becomes visible.
func (d *taskDeps) materializeOutbox(env *actorrt.PersistedEnvelope[TaskCtrl, TaskDomain]) error {
	events := env.Domain.PendingEvents
	if d.suppressNonDaprOutbox && len(events) > 0 {
		events = filterHostedOutboxEvents(events)
	}
	if len(env.Outbox)+len(events) > tasktypes.MaxPendingOutboxEvents {
		return tasktypes.ErrOutboxBackpressure
	}
	if len(env.Outbox) > tasktypes.MaxPendingOutboxEvents {
		return tasktypes.ErrOutboxBackpressure
	}
	if len(events) == 0 {
		env.Domain.PendingEvents = nil
		return nil
	}
	actorID := ""
	if d.actor != nil {
		actorID = d.actor.ID()
	}
	for _, event := range events {
		env.NextOutboxSeq++
		env.Outbox = append(env.Outbox, protocol.OutboxEnvelope{
			MessageID:       fmt.Sprintf("%s|%s|%d", ActorType, actorID, env.NextOutboxSeq),
			Boundary:        protocol.HandoffBoundary(event.Boundary),
			SenderActorType: ActorType,
			SenderActorID:   actorID,
			TargetActorType: event.TargetActorType,
			TargetActorID:   event.TargetActorID,
			TargetMethod:    event.TargetMethod,
			Payload:         event.Payload,
			CreatedAt:       event.CreatedAt,
			CorrelationID:   event.EventID,
		})
	}
	env.Domain.PendingEvents = nil
	return nil
}

// filterHostedOutboxEvents suppresses logical dotted owners that Dapr cannot
// invoke while retaining the exact readiness event-journal route, which
// RelayBus settles durably without a Dapr actor invocation.
func filterHostedOutboxEvents(events []tasktypes.PendingEvent) []tasktypes.PendingEvent {
	filtered := make([]tasktypes.PendingEvent, 0, len(events))
	for _, event := range events {
		if !strings.Contains(event.TargetActorType, ".") || isReadinessJournalEvent(event) {
			filtered = append(filtered, event)
		}
	}
	return filtered
}

func isReadinessJournalEvent(event tasktypes.PendingEvent) bool {
	return event.TargetActorType == taskdomain.EventJournalTargetActorType &&
		event.TargetMethod == taskdomain.ReadinessChangedEventMethod
}

// MirrorTerminalPin mirrors the durable terminal pin into an external blob
// store hook. It is idempotent and best-effort: the durable ArtifactPin record
// is already committed with the terminal receipt.
func (a *TaskActor) MirrorTerminalPin(ctx context.Context) error {
	deps := a.deps()
	if deps == nil || deps.pinner == nil {
		return nil
	}
	env, err := a.loadEnvelopeOutsideTurn(ctx)
	if err != nil {
		return err
	}
	if env.Domain.Terminal != nil && env.Domain.Task != nil && env.Domain.Task.ArtifactPin.Holder != "" {
		return deps.pinner.PinArtifacts(ctx, env.Domain.Task.ArtifactPin)
	}
	return nil
}

// ReleaseTerminalPin releases the external mirror of a nib.terminal pin.
func (a *TaskActor) ReleaseTerminalPin(ctx context.Context, holder string) error {
	deps := a.deps()
	if deps == nil || deps.pinner == nil {
		return nil
	}
	return deps.pinner.UnpinArtifacts(ctx, holder)
}

func (a *TaskActor) loadEnvelopeOutsideTurn(ctx context.Context) (actorrt.PersistedEnvelope[TaskCtrl, TaskDomain], error) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	return a.loadEnvelope(ctx)
}
