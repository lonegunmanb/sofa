package actorrt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/dapr/go-sdk/actor"

	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// ReminderScheduler is the reminder adapter a migrated Actor injects. A nil
// scheduler disables reminder registration and cancellation.
type ReminderScheduler interface {
	RegisterReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error
	UnregisterReminder(ctx context.Context, actorType, actorID, reminderName string) error
}

// FallbackHandler is the synchronous in-process loopback used by legacy tests
// that inject neither a relay publisher nor a Dapr client.
type FallbackHandler struct {
	DeliverOutbox func(ctx context.Context, env protocol.OutboxEnvelope) protocol.AckVerdict
}

// Config configures one generated Actor's controlled runtime.
type Config[TCtrl any, TDom any] struct {
	ActorType string
	Boundary  protocol.HandoffBoundary
	// AckReminderName empty disables the dedicated ack timer (ProcessRegistryActor
	// relies on its periodic liveness reminder calling FlushHeadOutbox instead).
	// Non-empty (MergeActor uses "merge-ack-retry") means the runtime strictly
	// registers, re-arms and unregisters that reminder.
	AckReminderName string
	AckRetryPeriod  time.Duration
	// ActorIDFunc lazily resolves the actor instance Dapr addressed. A generated
	// Actor passes `a.ID` because the Dapr actor factory runs before SetID, so the
	// constructor cannot know the instance id. It is only consulted while the
	// runtime has no statically bound id, and it never writes runtime state, so
	// concurrent turns resolve the same id without a race.
	ActorIDFunc func() string
	// ReminderScheduler registers the ack reminder. Nil keeps reminder calls inert.
	ReminderScheduler ReminderScheduler
	RelayPublisher    relay.Publisher
	// HasDaprClient signals that a real Dapr client owns outbox dispatch, so the
	// runtime only arms the retry timer.
	HasDaprClient bool
	// TransformOutgoing refreshes every outgoing head payload (including retries)
	// from the freshest Control and Domain, e.g. same-epoch LatestTargetSHA.
	TransformOutgoing func(ctrl TCtrl, dom TDom, env protocol.OutboxEnvelope) protocol.OutboxEnvelope
	Fallback          FallbackHandler
	// AfterCommit runs OUTSIDE the turn mutex after a turn's envelope has been
	// durably committed and its outbox head settled. It is the only place a
	// generated actor may publish a best-effort side effect (a lifecycle event,
	// a projection notification): the commit already happened, so a failure here
	// is logged and swallowed instead of rolling the turn back.
	AfterCommit func(ctx context.Context)
	// SkipUnchangedSave suppresses the StateStore write of a turn whose envelope
	// is byte-identical to the last committed one. A short out-of-turn probe
	// (poll_trap NoQueue claim, a no-op heartbeat) then costs zero writes, which
	// is what keeps a fully-tainted maintenance window free of write
	// amplification. The comparison is a JSON byte comparison, not a structural
	// one, because both the in-memory and the Dapr state manager round-trip the
	// envelope through JSON: only identical bytes reconstruct an identical state.
	SkipUnchangedSave bool
	// BeforeSave runs INSIDE the Actor turn lock immediately before every
	// SaveAtomic. It is the write-ahead reminder hook: an actor that stages a
	// durable outbox or release obligation registers the retry reminder here and
	// returns any registration error, which aborts the save and leaves the prior
	// committed state intact. The hook may append outbox rows that were staged in
	// the domain document; those rows become durable in the same atomic save.
	BeforeSave func(ctx context.Context, env *PersistedEnvelope[TCtrl, TDom]) error
	// KeepReminder decides whether the retry reminder must stay armed after a
	// flush drained the outbox. A nil hook preserves the historical behaviour
	// (empty outbox => unregister). TaskActor overrides it so PendingReleases
	// keep the reminder alive until ClosedClaims confirmation.
	KeepReminder func(ctrl TCtrl, dom TDom) bool
	// AfterSaveError runs when BeforeSave or the state store write fails. It
	// lets an actor roll back external side effects that were staged for a save
	// that never became durable.
	AfterSaveError func(ctx context.Context, env *PersistedEnvelope[TCtrl, TDom], err error)
	// InvariantHook runs on every state transition before persistence. Returning
	// an error aborts the save and leaves the prior committed state intact.
	InvariantHook func(ctrl TCtrl, dom TDom) error
	// OnLoad runs once after an envelope is loaded from the state store, before
	// the turn reads it. It is the explicit migration boundary for persisted
	// legacy envelopes whose control projection predates a required field; a
	// no-op on current-format envelopes. Returning an error aborts the turn.
	OnLoad func(ctrl *TCtrl, dom *TDom) error
}

// Runtime is the generated Actor's persistence, outbox and reminder adapter.
type Runtime[TCtrl any, TDom any] struct {
	actorID string
	cfg     Config[TCtrl, TDom]

	// saveMu guards lastSave, the encoded envelope of the last successful save.
	// It is a separate mutex from the turn mutex: the baseline is only ever
	// touched by SaveAtomic, which the generated turn already serialises.
	saveMu   sync.Mutex
	lastSave []byte
}

// NewRuntime builds a Runtime bound to one actor id and configuration.
func NewRuntime[TCtrl any, TDom any](actorID string, cfg Config[TCtrl, TDom]) *Runtime[TCtrl, TDom] {
	return &Runtime[TCtrl, TDom]{actorID: actorID, cfg: cfg}
}

// ActorID returns the bound actor id.
func (r *Runtime[TCtrl, TDom]) ActorID() string { return r.actorID }

// ErrActorIDMismatch rejects a call that names an actor instance other than the
// one this runtime is bound to. The bound id is the single source of truth for
// state writes and reminder registration/cancellation, so a runtime can never
// act on another actor's key.
var ErrActorIDMismatch = errors.New("actorrt: actor id does not match the bound runtime")

// resolveActorID validates a caller-supplied actor id and returns the effective
// id every state write and reminder call must use. An empty argument means "the
// actor this runtime serves".
//
// A statically bound id is authoritative: a mismatching argument is rejected and
// ActorIDFunc is never consulted. Otherwise the id is resolved lazily from
// ActorIDFunc, which is what makes a Dapr-constructed Actor work even though the
// factory runs before SetID. The bound field is only ever read here, so two
// concurrent turns resolving the same instance cannot race.
func (r *Runtime[TCtrl, TDom]) resolveActorID(actorID string) (string, error) {
	if r.actorID != "" {
		if actorID != "" && actorID != r.actorID {
			return "", fmt.Errorf("%w: bound %q, got %q", ErrActorIDMismatch, r.actorID, actorID)
		}
		return r.actorID, nil
	}
	live := ""
	if r.cfg.ActorIDFunc != nil {
		live = r.cfg.ActorIDFunc()
	}
	if actorID != "" && live != "" && actorID != live {
		return "", fmt.Errorf("%w: resolved %q, got %q", ErrActorIDMismatch, live, actorID)
	}
	if actorID != "" {
		return actorID, nil
	}
	return live, nil
}

// Config returns a copy of the runtime configuration.
func (r *Runtime[TCtrl, TDom]) Config() Config[TCtrl, TDom] { return r.cfg }

// LoadEnvelope reads the single actor envelope. An absent key yields a zero
// envelope rather than an error.
func LoadEnvelope[TCtrl any, TDom any](ctx context.Context, sm actor.StateManagerContext) (PersistedEnvelope[TCtrl, TDom], error) {
	var env PersistedEnvelope[TCtrl, TDom]
	if sm == nil {
		return env, errors.New("actorrt: state manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	present, err := sm.Contains(ctx, KeyActorEnvelope)
	if err != nil {
		return env, err
	}
	if !present {
		return env, nil
	}
	if err := sm.Get(ctx, KeyActorEnvelope, &env); err != nil {
		return env, err
	}
	// json:"payload" without omitempty round-trips an absent payload as the
	// literal token null, which is non-empty bytes. Normalise it so callers can
	// keep using len(Payload) == 0 to mean "no payload yet".
	for i := range env.Outbox {
		if string(env.Outbox[i].Payload) == "null" {
			env.Outbox[i].Payload = nil
		}
	}
	return env, nil
}

// LoadEnvelopeSeeded reads the single actor envelope like LoadEnvelope, but an
// absent key yields the supplied initial control and domain values instead of a
// zero envelope. Generated actors use it so their persisted control state starts
// from the same defaults the TLA+ model seeds in Init.
func LoadEnvelopeSeeded[TCtrl any, TDom any](
	ctx context.Context,
	sm actor.StateManagerContext,
	initCtrl TCtrl,
	initDom TDom,
) (PersistedEnvelope[TCtrl, TDom], error) {
	if sm == nil {
		return PersistedEnvelope[TCtrl, TDom]{}, errors.New("actorrt: state manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	present, err := sm.Contains(ctx, KeyActorEnvelope)
	if err != nil {
		return PersistedEnvelope[TCtrl, TDom]{}, err
	}
	if !present {
		return PersistedEnvelope[TCtrl, TDom]{Control: initCtrl, Domain: initDom}, nil
	}
	return LoadEnvelope[TCtrl, TDom](ctx, sm)
}

// SaveAtomic commits Control + Domain + Outbox under the single envelope key in
// one Set plus one Save. Any failure flushes the state manager cache so staged
// bytes can never leak into the next turn.
func SaveAtomic[TCtrl any, TDom any](
	ctx context.Context,
	sm actor.StateManagerContext,
	actorType, actorID string,
	env PersistedEnvelope[TCtrl, TDom],
) error {
	if sm == nil {
		return errors.New("actorrt: state manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := sm.Set(ctx, KeyActorEnvelope, env); err != nil {
		sm.Flush(ctx)
		return err
	}
	if err := sm.Save(ctx); err != nil {
		sm.Flush(ctx)
		return err
	}
	EmitTransitionTrace(actorType, actorID, "SaveAtomic",
		"control", env.Control, "domain", env.Domain, "outbox_len", len(env.Outbox))
	return nil
}

// LoadEnvelope reads the bound actor's envelope.
func (r *Runtime[TCtrl, TDom]) LoadEnvelope(ctx context.Context, sm actor.StateManagerContext) (PersistedEnvelope[TCtrl, TDom], error) {
	return LoadEnvelope[TCtrl, TDom](ctx, sm)
}

// LoadEnvelopeSeeded reads the bound actor's envelope, seeding absent state. It records
// the loaded envelope as the save baseline, so a turn that changes nothing (a stale claim
// rejection, a NoQueue probe) skips the StateStore write even on the first request after a
// restart, when the runtime otherwise has no baseline yet.
func (r *Runtime[TCtrl, TDom]) LoadEnvelopeSeeded(
	ctx context.Context,
	sm actor.StateManagerContext,
	initCtrl TCtrl,
	initDom TDom,
) (PersistedEnvelope[TCtrl, TDom], error) {
	env, err := LoadEnvelopeSeeded[TCtrl, TDom](ctx, sm, initCtrl, initDom)
	if err != nil {
		return env, err
	}
	if r.cfg.OnLoad != nil {
		if err := r.cfg.OnLoad(&env.Control, &env.Domain); err != nil {
			return env, err
		}
	}
	if encoded, marshalErr := json.Marshal(env); marshalErr == nil {
		r.saveMu.Lock()
		r.lastSave = encoded
		r.saveMu.Unlock()
	}
	return env, nil
}

// SaveAtomic commits the envelope atomically for the bound actor identity.
//
// When SkipUnchangedSave is set, an envelope whose encoding matches the last
// committed one is not written at all: the turn changed nothing a reader could
// observe, so the StateStore round-trip is pure overhead.
func (r *Runtime[TCtrl, TDom]) SaveAtomic(ctx context.Context, sm actor.StateManagerContext, env PersistedEnvelope[TCtrl, TDom]) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.cfg.BeforeSave != nil {
		if err := r.cfg.BeforeSave(ctx, &env); err != nil {
			r.afterSaveError(ctx, &env, err)
			return err
		}
	}
	if r.cfg.InvariantHook != nil {
		if err := r.cfg.InvariantHook(env.Control, env.Domain); err != nil {
			r.afterSaveError(ctx, &env, err)
			return err
		}
	}
	if !r.cfg.SkipUnchangedSave {
		if err := SaveAtomic(ctx, sm, r.cfg.ActorType, r.actorID, env); err != nil {
			r.afterSaveError(ctx, &env, err)
			return err
		}
		return nil
	}
	encoded, err := json.Marshal(env)
	if err != nil {
		// An envelope that cannot be encoded is exactly the case the real save
		// must report, so it is not short-circuited here.
		if saveErr := SaveAtomic(ctx, sm, r.cfg.ActorType, r.actorID, env); saveErr != nil {
			r.afterSaveError(ctx, &env, saveErr)
			return saveErr
		}
		return nil
	}
	if r.savedEnvelopeEqual(encoded) {
		return nil
	}
	if err := SaveAtomic(ctx, sm, r.cfg.ActorType, r.actorID, env); err != nil {
		r.afterSaveError(ctx, &env, err)
		return err
	}
	r.saveMu.Lock()
	r.lastSave = encoded
	r.saveMu.Unlock()
	return nil
}

func (r *Runtime[TCtrl, TDom]) afterSaveError(
	ctx context.Context,
	env *PersistedEnvelope[TCtrl, TDom],
	saveErr error,
) {
	if r.cfg.AfterSaveError == nil {
		return
	}
	r.cfg.AfterSaveError(ctx, env, saveErr)
}

// savedEnvelopeEqual reports whether encoded is byte-identical to the last
// committed envelope. An unset baseline never matches, so the first turn of an
// instance always writes.
func (r *Runtime[TCtrl, TDom]) savedEnvelopeEqual(encoded []byte) bool {
	r.saveMu.Lock()
	defer r.saveMu.Unlock()
	return len(r.lastSave) > 0 && bytes.Equal(r.lastSave, encoded)
}

// afterCommit runs the configured post-commit hook. It never fails a committed
// turn: a dropped notification is always preferable to a rolled-back commit.
func (r *Runtime[TCtrl, TDom]) afterCommit(ctx context.Context) {
	if r.cfg.AfterCommit == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.cfg.AfterCommit(ctx)
}

// FlushHeadOutbox delivers only the durable queue head. initCtrl/initDom seed an
// absent envelope. The caller's mu guards the state read and the outgoing
// payload refresh; the actual send happens outside it.
func (r *Runtime[TCtrl, TDom]) FlushHeadOutbox(
	ctx context.Context,
	mu *sync.Mutex,
	sm actor.StateManagerContext,
	actorID string,
	initCtrl TCtrl,
	initDom TDom,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if mu == nil {
		return errors.New("actorrt: turn mutex is required")
	}
	effectiveID, err := r.resolveActorID(actorID)
	if err != nil {
		return err
	}

	mu.Lock()
	env, err := r.loadOrInitLocked(ctx, sm, initCtrl, initDom)
	if err != nil {
		mu.Unlock()
		return err
	}
	if len(env.Outbox) == 0 {
		if !r.keepReminder(env.Control, env.Domain) {
			// Unregister strictly inside the turn-lock critical section, where the
			// empty queue was observed, so a concurrent turn can never lose the
			// retry timer it just armed.
			r.unregisterAckReminder(ctx, effectiveID)
		}
		mu.Unlock()
		// The turn committed and has nothing to deliver: this is still the point
		// where post-commit side effects may run.
		r.afterCommit(ctx)
		return nil
	}
	head := env.Outbox[0]
	if r.cfg.TransformOutgoing != nil {
		head = r.cfg.TransformOutgoing(env.Control, env.Domain, head)
	}
	mu.Unlock()

	// An explicitly injected loopback is a stronger statement than "a Dapr client
	// exists": a cross-package Dapr integration test injects its direct-dispatch
	// function here, so it must be honoured before the HasDaprClient early return
	// that expects the sidecar to own dispatch.
	r.afterCommit(ctx)

	switch {
	case r.cfg.RelayPublisher != nil:
		r.registerAckReminder(ctx, effectiveID)
		if err := r.cfg.RelayPublisher.PublishOutbox(ctx, head); err != nil {
			slog.Warn("actorrt: failed to publish outbox envelope",
				"actor_type", r.cfg.ActorType,
				"actor_id", effectiveID,
				"message_id", head.MessageID,
				"target_actor_type", head.TargetActorType,
				"target_actor_id", head.TargetActorID,
				"target_method", head.TargetMethod,
				"err", err,
			)
		}
		return nil
	case r.cfg.Fallback.DeliverOutbox != nil:
		return r.drainFallback(ctx, mu, sm, head, effectiveID)
	case r.cfg.HasDaprClient:
		r.registerAckReminder(ctx, effectiveID)
		return nil
	default:
		// No transport configured: keep the row durable and arm the retry timer so a
		// later real publisher can pick it up.
		r.registerAckReminder(ctx, effectiveID)
		return nil
	}
}

// AckOutbox settles one delivered envelope through the shared protocol table.
func (r *Runtime[TCtrl, TDom]) AckOutbox(
	ctx context.Context,
	mu *sync.Mutex,
	sm actor.StateManagerContext,
	actorID string,
	initCtrl TCtrl,
	initDom TDom,
	req *protocol.AckOutboxReq,
) (*protocol.AckOutboxResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("actorrt: ack outbox request is nil")
	}
	if mu == nil {
		return nil, errors.New("actorrt: turn mutex is required")
	}
	effectiveID, err := r.resolveActorID(actorID)
	if err != nil {
		return nil, err
	}

	directive := protocol.LookupOutboxTransition(r.cfg.Boundary, protocol.OutboxPendingAck, req.Verdict)
	if !directive.ClearOutboxItem {
		mu.Lock()
		env, err := r.loadOrInitLocked(ctx, sm, initCtrl, initDom)
		mu.Unlock()
		if err != nil {
			return nil, err
		}
		if len(env.Outbox) > 0 {
			// A retryable verdict keeps the durable row but must re-arm the retry
			// timer, otherwise a consumed reminder strands the head forever.
			r.registerAckReminder(ctx, effectiveID)
		}
		return &protocol.AckOutboxResp{Cleared: false, Empty: len(env.Outbox) == 0}, nil
	}

	mu.Lock()
	env, err := r.loadOrInitLocked(ctx, sm, initCtrl, initDom)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	cleared := false
	wasHead := false
	remaining := make([]protocol.OutboxEnvelope, 0, len(env.Outbox))
	for index, item := range env.Outbox {
		// Exactly one row may settle per ack: a duplicated MessageID must never let
		// a stale ack erase a row that was never delivered.
		if !cleared && item.MessageID == req.MessageID {
			if index == 0 {
				wasHead = true
			}
			cleared = true
			continue
		}
		remaining = append(remaining, item)
	}
	if cleared {
		env.Outbox = remaining
		if saveErr := r.SaveAtomic(ctx, sm, env); saveErr != nil {
			mu.Unlock()
			return nil, saveErr
		}
	}
	empty := len(env.Outbox) == 0
	if empty && !r.keepReminder(env.Control, env.Domain) {
		r.unregisterAckReminder(ctx, effectiveID)
	}
	mu.Unlock()

	if empty {
		return &protocol.AckOutboxResp{Cleared: cleared, Empty: true}, nil
	}
	if cleared && wasHead {
		if flushErr := r.FlushHeadOutbox(ctx, mu, sm, effectiveID, initCtrl, initDom); flushErr != nil {
			return nil, flushErr
		}
	}
	return &protocol.AckOutboxResp{Cleared: cleared, Empty: false}, nil
}

// loadOrInitLocked loads the envelope, seeding absent state with the supplied
// control and domain values. The caller holds the turn mutex.
func (r *Runtime[TCtrl, TDom]) loadOrInitLocked(
	ctx context.Context,
	sm actor.StateManagerContext,
	initCtrl TCtrl,
	initDom TDom,
) (PersistedEnvelope[TCtrl, TDom], error) {
	if sm == nil {
		return PersistedEnvelope[TCtrl, TDom]{}, errors.New("actorrt: state manager is nil")
	}
	present, err := sm.Contains(ctx, KeyActorEnvelope)
	if err != nil {
		return PersistedEnvelope[TCtrl, TDom]{}, err
	}
	if !present {
		return PersistedEnvelope[TCtrl, TDom]{Control: initCtrl, Domain: initDom}, nil
	}
	env, err := LoadEnvelope[TCtrl, TDom](ctx, sm)
	if err != nil {
		return PersistedEnvelope[TCtrl, TDom]{}, err
	}
	return env, nil
}

// drainFallback synchronously loops the loopback delivery until the head settles
// or a retryable verdict re-arms the timer.
func (r *Runtime[TCtrl, TDom]) drainFallback(
	ctx context.Context,
	mu *sync.Mutex,
	sm actor.StateManagerContext,
	head protocol.OutboxEnvelope,
	effectiveID string,
) error {
	for {
		verdict := r.cfg.Fallback.DeliverOutbox(ctx, head)
		directive := protocol.LookupOutboxTransition(r.cfg.Boundary, protocol.OutboxPendingAck, verdict)
		if !directive.ClearOutboxItem {
			r.registerAckReminder(ctx, effectiveID)
			return nil
		}

		mu.Lock()
		env, err := LoadEnvelope[TCtrl, TDom](ctx, sm)
		if err != nil {
			mu.Unlock()
			return err
		}
		removed := false
		remaining := make([]protocol.OutboxEnvelope, 0, len(env.Outbox))
		for index, item := range env.Outbox {
			if !removed && item.MessageID == head.MessageID {
				removed = true
				if index == 0 {
					// Only the queue head can be settled by a head delivery.
					continue
				}
			}
			remaining = append(remaining, item)
		}
		if !removed {
			mu.Unlock()
			return nil
		}
		env.Outbox = remaining
		if err := r.SaveAtomic(ctx, sm, env); err != nil {
			mu.Unlock()
			return err
		}
		if len(remaining) == 0 {
			if !r.keepReminder(env.Control, env.Domain) {
				r.unregisterAckReminder(ctx, effectiveID)
			}
			mu.Unlock()
			return nil
		}
		head = remaining[0]
		if r.cfg.TransformOutgoing != nil {
			head = r.cfg.TransformOutgoing(env.Control, env.Domain, head)
		}
		mu.Unlock()
	}
}

func (r *Runtime[TCtrl, TDom]) keepReminder(ctrl TCtrl, dom TDom) bool {
	if r.cfg.KeepReminder == nil {
		return false
	}
	return r.cfg.KeepReminder(ctrl, dom)
}

func (r *Runtime[TCtrl, TDom]) ackRetryPeriod() time.Duration {
	if r.cfg.AckRetryPeriod > 0 {
		return r.cfg.AckRetryPeriod
	}
	return OutboxRetryBaseFromEnv()
}

// ackReminderCallTimeout bounds one retry-reminder registration or cancellation.
const ackReminderCallTimeout = protocol.DefaultFastActorRPCTimeout

// detachedReminderContext bounds a reminder side call without inheriting the
// caller's cancellation. The retry timer is a durable obligation of the outbox:
// an expired or canceled turn must never prevent the timer from being armed or
// cleared, which would strand a durable head forever.
func detachedReminderContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), ackReminderCallTimeout)
}

// registerAckReminder arms the ack timer for the effective actor instance. An
// empty AckReminderName disables both registration and cancellation
// (process-registry style actors drive FlushHeadOutbox from their own periodic
// reminder), and an unresolved id keeps the runtime inert.
func (r *Runtime[TCtrl, TDom]) registerAckReminder(ctx context.Context, actorID string) {
	if r.cfg.AckReminderName == "" || r.cfg.ReminderScheduler == nil || actorID == "" {
		return
	}
	period := r.ackRetryPeriod()
	callCtx, cancel := detachedReminderContext(ctx)
	defer cancel()
	_ = r.cfg.ReminderScheduler.RegisterReminder(
		callCtx, r.cfg.ActorType, actorID, r.cfg.AckReminderName, period, period,
	)
}

// unregisterAckReminder cancels the effective actor instance's ack timer.
func (r *Runtime[TCtrl, TDom]) unregisterAckReminder(ctx context.Context, actorID string) {
	if r.cfg.AckReminderName == "" || r.cfg.ReminderScheduler == nil || actorID == "" {
		return
	}
	callCtx, cancel := detachedReminderContext(ctx)
	defer cancel()
	_ = r.cfg.ReminderScheduler.UnregisterReminder(callCtx, r.cfg.ActorType, actorID, r.cfg.AckReminderName)
}
