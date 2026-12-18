package task

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// TaskEventNotifier observes committed task status and log events outside the
// turn lock. It must not fail the committed turn.
type TaskEventNotifier func(notification tasktypes.TaskEventNotification)

// Options configures the generated TaskActor boundaries.
type Options struct {
	ClientProvider    func() daprclient.Client
	ReminderScheduler actorrt.ReminderScheduler
	Clock             func() time.Time
	Pinner            tasktypes.ArtifactPinner
	Releaser          tasktypes.ClaimReleaser
	RelayPublisher    relay.Publisher
	TerminalNotifier  TerminalNotifier
	EventNotifier     TaskEventNotifier
	HasDaprClient     bool
	Fallback          actorrt.FallbackHandler
	BaseContext       func() context.Context
}

// taskDeps holds the per-instance boundaries of the generated actor. It lives
// on the hand-written TaskLogic because a spec without Effects generates no fx
// field on the actor struct.
type taskDeps struct {
	actor             *TaskActor
	reminderScheduler actorrt.ReminderScheduler
	pinner            tasktypes.ArtifactPinner
	releaser          tasktypes.ClaimReleaser
	clock             func() time.Time
	baseContext       func() context.Context
	clientProvider    func() daprclient.Client
	releasing         atomic.Bool
	terminalNotifier  TerminalNotifier
	eventNotifier     TaskEventNotifier
	mirroring         atomic.Bool
	mirrorMu          sync.Mutex
	lastPinnedKey     string
	lastNotifiedKey   string
	lastStatusKey     string
	lastReleasedKey   string
	pendingPin        tasktypes.ArtifactPin
	hasPendingPin     bool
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
		actor:             a,
		reminderScheduler: opts.ReminderScheduler,
		pinner:            opts.Pinner,
		releaser:          opts.Releaser,
		clock:             clock,
		baseContext:       opts.BaseContext,
		clientProvider:    opts.ClientProvider,
		terminalNotifier:  opts.TerminalNotifier,
		eventNotifier:     opts.EventNotifier,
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
	return len(dom.PendingReleases) > 0
}

func (d *taskDeps) needsRetry(env actorrt.PersistedEnvelope[TaskCtrl, TaskDomain]) bool {
	return len(env.Outbox) > 0 || len(env.Domain.PendingReleases) > 0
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
	if d == nil || d.actor == nil || d.actor.ID() == "" {
		return
	}
	d.processPendingReleases(ctx)
	d.syncTerminalSideEffects(ctx)
	d.notifyTaskStatus(ctx)
}

func (d *taskDeps) notifyTaskStatus(ctx context.Context) {
	if d == nil || d.eventNotifier == nil || d.actor == nil || d.actor.ID() == "" {
		return
	}
	env, err := d.actor.loadEnvelopeOutsideTurn(ctx)
	if err != nil || env.Domain.Task == nil || env.Domain.Task.Status != model.TaskStatusRunning {
		return
	}
	rec := env.Domain.Task
	key := fmt.Sprintf("%s|%d|%d|%s|%s", rec.TaskID, rec.Generation, rec.Attempt, rec.LeaseID, rec.Status)
	if !d.markOnce(&d.lastStatusKey, key) {
		return
	}
	runID, nodeAddr, epoch := taskNotificationScope(rec)
	d.eventNotifier(tasktypes.TaskEventNotification{
		Type:       "task_running",
		TaskID:     rec.TaskID,
		Generation: rec.Generation,
		Status:     rec.Status,
		RunID:      runID,
		NodeAddr:   nodeAddr,
		Epoch:      epoch,
	})
}

func taskNotificationScope(rec *taskdomain.TaskRecord) (string, string, uint64) {
	if rec == nil {
		return "", "", 0
	}
	var meta tasktypes.TaskLogEvent
	if len(rec.Spec.Payload) > 0 {
		_ = json.Unmarshal(rec.Spec.Payload, &meta)
	}
	runID := meta.RunID
	if runID == "" {
		runID = rec.Spec.Owner.ID
	}
	nodeAddr := meta.NodeAddr
	if nodeAddr == "" {
		nodeAddr = rec.Spec.Owner.SubID
	}
	return runID, nodeAddr, meta.Epoch
}

func (d *taskDeps) notifyTaskLogEvents(rec *taskdomain.TaskRecord, events []tasktypes.TaskLogEvent) {
	if d == nil || d.eventNotifier == nil || rec == nil || len(events) == 0 {
		return
	}
	runID, nodeAddr, epoch := taskNotificationScope(rec)
	for i := range events {
		event := cloneNotificationEvent(events[i])
		if event.RunID != "" {
			runID = event.RunID
		}
		if event.NodeAddr != "" {
			nodeAddr = event.NodeAddr
		}
		if event.Epoch > 0 {
			epoch = event.Epoch
		}
		d.eventNotifier(tasktypes.TaskEventNotification{
			Type:       "task_log",
			TaskID:     rec.TaskID,
			Generation: rec.Generation,
			Status:     rec.Status,
			RunID:      runID,
			NodeAddr:   nodeAddr,
			Epoch:      epoch,
			Event:      &event,
		})
	}
}

func cloneNotificationEvent(in tasktypes.TaskLogEvent) tasktypes.TaskLogEvent {
	out := in
	if in.Usage != nil {
		usage := *in.Usage
		out.Usage = &usage
	}
	return out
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
	switch verdict {
	case taskdomain.ReleaseWaitingHuman:
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		if ctrl.Status == "PAUSING" {
			ctrl.Status = "WAITING_HUMAN"
		}
	case taskdomain.ReleasePaused:
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		if ctrl.Status == "PAUSING" {
			ctrl.Status = "PAUSED"
		}
	case taskdomain.ReleaseRequeued:
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		if ctrl.Status == "PAUSING" {
			ctrl.Status = "QUEUED"
		}
	}
	if saveErr := a.saveEnvelope(ctx, sm, ctrl, dom, env.Outbox, env.NextOutboxSeq); saveErr != nil {
		return
	}
	if len(env.Outbox) == 0 && len(dom.PendingEvents) == 0 && !deps.keepReminder(ctrl, dom) {
		deps.unregisterRetry(ctx)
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

// WaitHuman parks the task into WAITING_HUMAN bound to DecisionID. It is
// hand-written because the generated contract predates the generic Decision
// Center, and it reuses the same turn lock, atomic save and outbox flush as
// every generated turn so reminder invariants stay intact.
func (a *TaskActor) WaitHuman(ctx context.Context, req *tasktypes.WaitHumanReq) (*tasktypes.WaitHumanResp, error) {
	if req == nil {
		return nil, errors.New("TaskActor: WaitHuman request is nil")
	}
	a.turnMu.Lock()
	sm := a.GetStateManager()
	env, err := a.loadEnvelope(ctx)
	if err != nil {
		a.turnMu.Unlock()
		return nil, err
	}
	dom, cloneErr := actorrt.CloneDomain(env.Domain)
	if cloneErr != nil {
		a.turnMu.Unlock()
		return nil, cloneErr
	}
	now := time.Now().UTC()
	if deps := a.deps(); deps != nil {
		now = deps.clock()
	}
	verdict, resp := taskdomain.WaitHuman(&dom, req, now)
	if verdict != taskdomain.WaitHumanAccepted && verdict != taskdomain.WaitHumanDuplicate {
		a.turnMu.Unlock()
		return resp, nil
	}
	nextCtrl := projectWaitHumanCtrl(env.Control, dom)
	if err := a.saveEnvelope(ctx, sm, nextCtrl, dom, env.Outbox, env.NextOutboxSeq); err != nil {
		a.turnMu.Unlock()
		return nil, err
	}
	a.turnMu.Unlock()
	if err := a.flushOutbox(ctx, sm); err != nil {
		return nil, err
	}
	return resp, nil
}

func projectWaitHumanCtrl(prev TaskCtrl, dom TaskDomain) TaskCtrl {
	ctrl := cloneTaskCtrl(prev)
	if dom.Task == nil {
		return ctrl
	}
	ctrl.Status = string(dom.Task.Status)
	ctrl.DecisionID = "d1"
	ctrl.LeaseHeld = false
	ctrl.RequeueAfterRelease = false
	if len(dom.PendingReleases) > 0 && !actorrt.SetHas(ctrl.PendingReleases, "l1") {
		ctrl.PendingReleases = actorrt.SetInsert(ctrl.PendingReleases, "l1")
	}
	return ctrl
}

// materializeOutbox converts staged domain events into the durable outbox of
// the same atomic save. It enforces the cap before any row becomes visible.
func (d *taskDeps) materializeOutbox(env *actorrt.PersistedEnvelope[TaskCtrl, TaskDomain]) error {
	events := env.Domain.PendingEvents
	if len(env.Outbox)+len(events) > tasktypes.MaxPendingOutboxEvents {
		return tasktypes.ErrOutboxBackpressure
	}
	if len(env.Outbox) > tasktypes.MaxPendingOutboxEvents {
		return tasktypes.ErrOutboxBackpressure
	}
	if len(events) == 0 {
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
