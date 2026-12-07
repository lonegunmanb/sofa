package actorrt

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/dapr/go-sdk/actor"

	"github.com/lonegunmanb/sofa/internal/actor/relay"
	"github.com/lonegunmanb/sofa/internal/protocol"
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
}

// Runtime is the generated Actor's persistence, outbox and reminder adapter.
type Runtime[TCtrl any, TDom any] struct {
	actorID string
	cfg     Config[TCtrl, TDom]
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

// boundActor validates a caller-supplied actor id and returns the bound id. An
// empty argument means "the bound actor"; any other value must match it exactly
// and is rejected before state or transport work begins.
func (r *Runtime[TCtrl, TDom]) boundActor(actorID string) (string, error) {
	if actorID != "" && actorID != r.actorID {
		return "", fmt.Errorf("%w: bound %q, got %q", ErrActorIDMismatch, r.actorID, actorID)
	}
	return r.actorID, nil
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
	return env, nil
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

// SaveAtomic commits the envelope atomically for the bound actor identity.
func (r *Runtime[TCtrl, TDom]) SaveAtomic(ctx context.Context, sm actor.StateManagerContext, env PersistedEnvelope[TCtrl, TDom]) error {
	return SaveAtomic(ctx, sm, r.cfg.ActorType, r.actorID, env)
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
	if _, err := r.boundActor(actorID); err != nil {
		return err
	}

	mu.Lock()
	env, err := r.loadOrInitLocked(ctx, sm, initCtrl, initDom)
	if err != nil {
		mu.Unlock()
		return err
	}
	if len(env.Outbox) == 0 {
		mu.Unlock()
		r.unregisterAckReminder(ctx)
		return nil
	}
	head := env.Outbox[0]
	if r.cfg.TransformOutgoing != nil {
		head = r.cfg.TransformOutgoing(env.Control, env.Domain, head)
	}
	mu.Unlock()

	switch {
	case r.cfg.RelayPublisher != nil:
		r.registerAckReminder(ctx)
		_ = r.cfg.RelayPublisher.PublishOutbox(ctx, head)
		return nil
	case r.cfg.HasDaprClient:
		r.registerAckReminder(ctx)
		return nil
	case r.cfg.Fallback.DeliverOutbox != nil:
		return r.drainFallback(ctx, mu, sm, head)
	default:
		// No transport configured: keep the row durable and arm the retry timer so a
		// later real publisher can pick it up.
		r.registerAckReminder(ctx)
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
	if _, err := r.boundActor(actorID); err != nil {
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
			r.registerAckReminder(ctx)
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
		if item.MessageID == req.MessageID {
			if !cleared && index == 0 {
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
	mu.Unlock()

	if empty {
		r.unregisterAckReminder(ctx)
		return &protocol.AckOutboxResp{Cleared: cleared, Empty: true}, nil
	}
	if cleared && wasHead {
		if flushErr := r.FlushHeadOutbox(ctx, mu, sm, r.actorID, initCtrl, initDom); flushErr != nil {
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
) error {
	for {
		verdict := r.cfg.Fallback.DeliverOutbox(ctx, head)
		directive := protocol.LookupOutboxTransition(r.cfg.Boundary, protocol.OutboxPendingAck, verdict)
		if !directive.ClearOutboxItem {
			r.registerAckReminder(ctx)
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
			mu.Unlock()
			r.unregisterAckReminder(ctx)
			return nil
		}
		head = remaining[0]
		if r.cfg.TransformOutgoing != nil {
			head = r.cfg.TransformOutgoing(env.Control, env.Domain, head)
		}
		mu.Unlock()
	}
}

func (r *Runtime[TCtrl, TDom]) ackRetryPeriod() time.Duration {
	if r.cfg.AckRetryPeriod > 0 {
		return r.cfg.AckRetryPeriod
	}
	return protocol.DefaultOutboxRetryPeriod
}

// registerAckReminder arms the ack timer for the bound actor. An empty
// AckReminderName disables both registration and cancellation (process-registry
// style actors drive FlushHeadOutbox from their own periodic reminder).
func (r *Runtime[TCtrl, TDom]) registerAckReminder(ctx context.Context) {
	if r.cfg.AckReminderName == "" || r.cfg.ReminderScheduler == nil || r.actorID == "" {
		return
	}
	period := r.ackRetryPeriod()
	_ = r.cfg.ReminderScheduler.RegisterReminder(
		ctx, r.cfg.ActorType, r.actorID, r.cfg.AckReminderName, period, period,
	)
}

// unregisterAckReminder cancels the bound actor's ack timer.
func (r *Runtime[TCtrl, TDom]) unregisterAckReminder(ctx context.Context) {
	if r.cfg.AckReminderName == "" || r.cfg.ReminderScheduler == nil || r.actorID == "" {
		return
	}
	_ = r.cfg.ReminderScheduler.UnregisterReminder(ctx, r.cfg.ActorType, r.actorID, r.cfg.AckReminderName)
}
