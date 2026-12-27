package registry

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	registrydomain "github.com/lonegunmanb/sofa/nib/actor/registry/domain"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/protocol"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
)

// noneValue is the sentinel the control projection uses for "unset". It must
// never enter a durable map value.
const noneValue = "none"

// defaultPingTimeout mirrors the legacy probe timeout fallback.
const defaultPingTimeout = 2 * time.Second

// Options configures ProcessRegistryActor timeouts, clocks, and Dapr boundaries.
//
// The field set intentionally matches the transitional
// internal/actor/registry.Options alias,
// so every host cuts over by changing only the constructor it calls.
type Options struct {
	ClientProvider    func() daprclient.Client
	Prober            regtypes.Prober
	DeadNotifier      regtypes.DeadNotifier
	ReminderScheduler regtypes.ReminderScheduler
	Clock             func() time.Time
	// Now overrides Clock for scheduler bookkeeping (pending queue, drain
	// reservations, DEAD retention). Tests inject it for deterministic placement.
	Now func() time.Time
	// RelayPublisher, when non-nil, routes dead notices through the durable
	// PendingDeadAcks outbox instead of the legacy fire-and-forget notifier.
	RelayPublisher relay.Publisher
	// ProbeDispatcher, when non-nil, receives SUSPECT snapshots after the actor
	// turn lock is released. Implementations MUST return promptly and run their
	// pings off-turn.
	ProbeDispatcher func([]regtypes.ProbeTargetSnapshot)
	// SchedulerAlg selects the wontonsched placement strategy. Empty falls back
	// to DefaultSchedulerAlg (spread); unknown values are normalized instead of
	// failing.
	SchedulerAlg      wontonsched.ScoringStrategy
	HeartbeatInterval time.Duration
	SuspectTimeout    time.Duration
	ProbeInterval     time.Duration
	DeadThreshold     int
	PingTimeout       time.Duration
	ReminderName      string
	// BaseContext supplies the context the out-of-turn effect boundary runs
	// under. The generated effect signatures carry no context, so hosts that need
	// request scoping (cancellation, deadlines, tracing) inject one here.
	BaseContext func() context.Context
	// EventPublisher receives the best-effort worker lifecycle events
	// (task_started, drained, taints_cleared, liveness_changed) AFTER the turn
	// that produced them has committed. A nil publisher keeps every event local:
	// the durable taint and drain state is unaffected.
	EventPublisher regtypes.WorkerEventPublisher
	// PubSubName and WorkerEventsTopic override the pubsub component and topic the
	// lifecycle events are published to.
	PubSubName        string
	WorkerEventsTopic string
}

// Config is the runtime configuration specialised to this actor's states.
type Config = actorrt.Config[RegistryCtrl, RegistryDomain]

// NewProcessRegistryActor constructs the generated ProcessRegistryActor state
// machine with the same defaults and optional boundary overrides the legacy
// actor accepted.
func NewProcessRegistryActor(opts Options) *ProcessRegistryActor {
	resolved := resolveRegistryOptions(opts)
	a := &ProcessRegistryActor{}
	deps := resolved.newEffects(a, opts)

	logic := NewRegistryLogicWithOptions(RegistryPolicy{
		SchedulerAlg:   opts.SchedulerAlg,
		SuspectTimeout: resolved.suspectTimeout,
		DeadThreshold:  resolved.deadThreshold,
		PingTimeout:    resolved.pingTimeout,
	}, func() int64 { return deps.now().UnixNano() })
	logic.SetHeartbeatInterval(resolved.heartbeatInterval)
	logic.effects = deps
	a.logic = logic

	cfg := Config{
		ActorType: ActorType,
		Boundary:  protocol.BoundaryRegistryToOwner,
		// The liveness reminder is the retry clock of this actor: it republishes
		// the durable REGISTRY_TO_OWNER head on every sweep, exactly like the
		// legacy actor, so no separate ack timer is armed.
		AckReminderName:   "",
		ActorIDFunc:       a.ID,
		RelayPublisher:    deps.relayPublisher,
		HasDaprClient:     deps.clientProvider != nil,
		TransformOutgoing: deps.transformOutgoing,
		Fallback:          actorrt.FallbackHandler{DeliverOutbox: deps.deliverOutbox},
		// Lifecycle events are published only after the turn committed and the
		// turn mutex is released, so a slow bus can never hold up placement.
		AfterCommit: deps.publishWorkerEvents,
		// A NoQueue short probe (or any turn that changed nothing) must not pay a
		// StateStore round-trip: the runtime skips a byte-identical envelope.
		SkipUnchangedSave: true,
		BeforeSave:        projectWorkerBatch,
		InvariantHook: func(ctrl RegistryCtrl, dom RegistryDomain) error {
			if err := CheckInvariants(ctrl); err != nil {
				return err
			}
			return logic.VerifyDomainParity(ctrl, dom)
		},
		OnLoad: func(ctrl *RegistryCtrl, dom *RegistryDomain) error {
			return logic.UpgradeLegacyRegistryControl(ctrl, dom)
		},
	}
	a.rt = actorrt.NewRuntime[RegistryCtrl, RegistryDomain]("", cfg)
	return a
}

type resolvedRegistryOptions struct {
	heartbeatInterval time.Duration
	suspectTimeout    time.Duration
	probeInterval     time.Duration
	deadThreshold     int
	pingTimeout       time.Duration
	clock             func() time.Time
	reminderName      string
}

func resolveRegistryOptions(opts Options) resolvedRegistryOptions {
	resolved := resolvedRegistryOptions{
		heartbeatInterval: opts.HeartbeatInterval,
		suspectTimeout:    opts.SuspectTimeout,
		probeInterval:     opts.ProbeInterval,
		deadThreshold:     opts.DeadThreshold,
		pingTimeout:       opts.PingTimeout,
		clock:             opts.Clock,
		reminderName:      strings.TrimSpace(opts.ReminderName),
	}
	if resolved.heartbeatInterval <= 0 {
		resolved.heartbeatInterval = regtypes.DefaultHeartbeatInterval
	}
	if resolved.suspectTimeout <= 0 {
		resolved.suspectTimeout = regtypes.DefaultSuspectTimeout
	}
	if resolved.probeInterval <= 0 {
		resolved.probeInterval = regtypes.DefaultProbeInterval
	}
	if resolved.deadThreshold <= 0 {
		resolved.deadThreshold = regtypes.DefaultDeadThreshold
	}
	if resolved.pingTimeout <= 0 {
		resolved.pingTimeout = defaultPingTimeout
		if resolved.probeInterval > 0 && resolved.probeInterval < resolved.pingTimeout {
			resolved.pingTimeout = resolved.probeInterval
		}
	}
	if resolved.clock == nil {
		resolved.clock = func() time.Time { return time.Now().UTC() }
	}
	if resolved.reminderName == "" {
		resolved.reminderName = regtypes.DefaultReminderName
	}
	return resolved
}

func (r resolvedRegistryOptions) newEffects(a *ProcessRegistryActor, opts Options) *registryEffects {
	deps := &registryEffects{
		actor:             a,
		clientProvider:    opts.ClientProvider,
		prober:            opts.Prober,
		deadNotifier:      opts.DeadNotifier,
		reminderScheduler: opts.ReminderScheduler,
		relayPublisher:    opts.RelayPublisher,
		probeDispatcher:   opts.ProbeDispatcher,
		clock:             r.clock,
		nowFn:             opts.Now,
		heartbeatInterval: r.heartbeatInterval,
		suspectTimeout:    r.suspectTimeout,
		probeInterval:     r.probeInterval,
		deadThreshold:     r.deadThreshold,
		pingTimeout:       r.pingTimeout,
		reminderName:      r.reminderName,
		schedulerAlg:      opts.SchedulerAlg,
		baseContext:       opts.BaseContext,
		eventPublisher:    opts.EventPublisher,
		eventPubSubName:   strings.TrimSpace(opts.PubSubName),
		eventTopic:        strings.TrimSpace(opts.WorkerEventsTopic),
	}
	if deps.clientProvider == nil {
		return deps
	}
	if deps.prober == nil {
		deps.prober = &daprProber{clientProvider: deps.clientProvider}
	}
	if deps.deadNotifier == nil {
		deps.deadNotifier = &daprDeadNotifier{clientProvider: deps.clientProvider}
	}
	if deps.reminderScheduler == nil {
		deps.reminderScheduler = &daprReminderScheduler{clientProvider: deps.clientProvider}
	}
	return deps
}

// SetStateManager binds state persistence to daprhost.NewActorStateManager when a
// Dapr client is available, while preserving direct StateManagerContext injection
// in unit tests. Activation is also where the periodic liveness reminder is
// ensured, because every generated turn is effect-free.
func (a *ProcessRegistryActor) SetStateManager(sm actor.StateManagerContext) {
	if deps := a.deps(); deps != nil && deps.clientProvider != nil {
		if c := deps.clientProvider(); c != nil {
			if bound := daprhost.NewActorStateManager(a.Type(), a.ID(), c); bound != nil {
				a.ServerImplBaseCtx.SetStateManager(bound)
				a.EnsureLivenessReminder(a.baseContext())
				return
			}
		}
	}
	a.ServerImplBaseCtx.SetStateManager(sm)
	// Activation is the only moment an instance can arm its periodic sweep
	// without racing a turn; an unknown id defers arming to the first turn that
	// resolves one.
	a.EnsureLivenessReminder(a.baseContext())
	a.reconcileRestoredState(a.baseContext())
}

// deps exposes the injected boundary of this instance. It lives on the
// hand-written RegistryLogic because a specification without effects generates
// no `fx` field on the actor struct.
func (a *ProcessRegistryActor) deps() *registryEffects {
	if a == nil {
		return nil
	}
	logic, ok := a.logic.(*RegistryLogic)
	if !ok || logic == nil {
		return nil
	}
	return logic.effects
}

func (a *ProcessRegistryActor) baseContext() context.Context {
	deps := a.deps()
	if deps != nil && deps.baseContext != nil {
		if ctx := deps.baseContext(); ctx != nil {
			return ctx
		}
	}
	return context.Background()
}

// snapshot reads the persisted control projection and a deep copy of the domain.
func (a *ProcessRegistryActor) snapshot(ctx context.Context) (RegistryCtrl, RegistryDomain, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	env, err := a.loadEnvelope(ctx)
	if err != nil {
		return RegistryCtrl{}, RegistryDomain{}, err
	}
	ctrl := env.Control
	if ctrl.DrainPhase == "" {
		ctrl = defaultRegistryCtrl()
	}
	dom, cloneErr := actorrt.CloneDomain(env.Domain)
	if cloneErr != nil {
		return RegistryCtrl{}, RegistryDomain{}, cloneErr
	}
	if dom.Processes == nil {
		dom = NewRegistryDomain()
	}
	return ctrl, dom, nil
}

// reconcileRestoredState persists the load-time repairs of a restored document.
// The generated projection reconciles a copy for the operator, and the legacy
// actor persisted that repair on every read; the model-driven actor cannot write
// from a read-only turn, so activation performs it once instead.
func (a *ProcessRegistryActor) reconcileRestoredState(ctx context.Context) {
	sm := a.GetStateManager()
	if sm == nil || ctx == nil {
		return
	}
	env, err := a.loadEnvelope(ctx)
	if err != nil || env.Domain.Processes == nil {
		return
	}
	logic, ok := a.logic.(*RegistryLogic)
	if !ok || logic == nil {
		return
	}
	dom, cloneErr := actorrt.CloneDomain(env.Domain)
	if cloneErr != nil {
		return
	}
	if !registrydomain.Reconcile(&dom, logic.Policy(), logic.clock()) {
		return
	}
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	_ = a.saveEnvelope(ctx, sm, env.Control, dom, env.Outbox, env.NextOutboxSeq)
}

// EnsureLivenessReminder registers the periodic probe reminder exactly once per
// actor instance. A missing boundary or a sidecar rejection is never fatal: the
// sweep is repeated on the next activation.
func (a *ProcessRegistryActor) EnsureLivenessReminder(ctx context.Context) {
	deps := a.deps()
	if deps == nil {
		return
	}
	deps.ensureReminder(ctx, a)
}

// ReminderCall resumes the durable liveness sweep, dispatches the SUSPECT probes
// it collected, then republishes whatever REGISTRY_TO_OWNER notice is still
// unacknowledged.
func (a *ProcessRegistryActor) ReminderCall(reminderName string, raw []byte, _, _ string) {
	deps := a.deps()
	if deps == nil {
		return
	}
	if name := strings.TrimSpace(reminderName); name != "" && name != deps.reminderName && name != LivenessReminderName {
		// An unknown reminder belongs to no action of this specification.
		return
	}
	ctx := a.baseContext()
	// A reminder delivered to an instance that armed under an unresolved id must
	// re-arm itself here: EnsureLivenessReminder is once-guarded, so this is cheap.
	a.EnsureLivenessReminder(ctx)
	epoch := uint64(0)
	if ctrl, _, err := a.snapshot(ctx); err == nil {
		epoch = ctrl.DrainEpoch
	}
	payload := raw
	if len(payload) == 0 {
		payload, _ = json.Marshal(LivenessSweepRequest{Epoch: epoch})
	}
	// DispatchReminder routes the spec-bound reminder to the generated
	// LivenessSweep turn, which ages workers, collects probe targets and expires
	// the queue/drain bookkeeping.
	if _, err := a.DispatchReminder(ctx, LivenessReminderName, payload); err != nil {
		return
	}
	deps.dispatchProbes(ctx, a)
	if err := a.publishDeadNotices(ctx); err != nil {
		return
	}
	_ = a.flushOutbox(ctx, a.GetStateManager())
}

// publishDeadNotices drains the durable PendingDeadAcks FIFO into the shared
// outbox inside one fenced turn. A notice is appended exactly once (deduplicated
// by MessageID) and every row settled by an ack is dropped from the FIFO, so the
// queue is self-cleaning across restarts.
func (a *ProcessRegistryActor) publishDeadNotices(ctx context.Context) error {
	deps := a.deps()
	if deps == nil {
		return nil
	}
	sm := a.GetStateManager()
	if sm == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.turnMu.Lock()
	env, err := a.loadEnvelope(ctx)
	if err != nil {
		a.turnMu.Unlock()
		return err
	}
	dom := env.Domain
	if dom.Processes == nil {
		dom = NewRegistryDomain()
	}
	outbox := env.Outbox
	seq := env.NextOutboxSeq
	dirty := false

	// Settle the FIFO: a published notice whose row already left the outbox has
	// been acknowledged, so it no longer needs to be remembered.
	inOutbox := make(map[string]bool, len(outbox))
	for _, row := range outbox {
		inOutbox[row.MessageID] = true
	}
	for _, notice := range dom.DeadNotices() {
		if dom.DeadAckPublished(notice.MessageID) && !inOutbox[notice.MessageID] {
			if registrydomain.RemoveDeadAck(&dom, notice.MessageID) {
				dirty = true
			}
		}
	}

	for _, notice := range dom.UnpublishedDeadAcks() {
		if inOutbox[notice.MessageID] {
			// The row is already durable (a crash landed between the outbox save
			// and the published marker): only the marker is missing.
			registrydomain.MarkDeadAckPublished(&dom, notice.MessageID)
			dirty = true
			continue
		}
		seq++
		outbox = append(outbox, protocol.OutboxEnvelope{
			MessageID:       notice.MessageID,
			Boundary:        protocol.BoundaryRegistryToOwner,
			SenderActorType: ActorType,
			SenderActorID:   a.ID(),
			TargetActorType: notice.OwnerActorType,
			TargetActorID:   notice.OwnerActorID,
			TargetMethod:    "OnWorkerDead",
			CorrelationID:   notice.MessageID,
			CreatedAt:       notice.CreatedAt,
		})
		registrydomain.MarkDeadAckPublished(&dom, notice.MessageID)
		dirty = true
		inOutbox[notice.MessageID] = true
	}
	if !dirty {
		a.turnMu.Unlock()
		return nil
	}
	if err := a.saveEnvelope(ctx, sm, env.Control, dom, outbox, seq); err != nil {
		a.turnMu.Unlock()
		return err
	}
	a.turnMu.Unlock()
	return nil
}

// livenessReminderInterval is the period the durable probe reminder is armed
// with.
func (e *registryEffects) livenessReminderInterval() time.Duration {
	if e == nil || e.probeInterval <= 0 {
		return regtypes.DefaultProbeInterval
	}
	return e.probeInterval
}

// errors surfaced to hosts that address this package directly.
var (
	// ErrActorNotInitialised reports a zero-value actor that was never built
	// through NewProcessRegistryActor.
	ErrActorNotInitialised = errors.New("registry: actor is not initialised")
	// ErrNoStateManager reports a turn attempted before Dapr bound the state
	// manager.
	ErrNoStateManager = errors.New("registry: state manager is not bound")
)

var _ actor.ReminderCallee = (*ProcessRegistryActor)(nil)
