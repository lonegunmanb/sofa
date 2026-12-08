# Contract: `internal/actorrt` atomic envelope runtime

## Persistence

```
KeyActorEnvelope = "sofa:actor:envelope"
PersistedEnvelope[TCtrl, TDom] = { control: TCtrl, domain: TDom, outbox: []protocol.OutboxEnvelope }
```

### `SaveAtomic(ctx, sm, actorType, actorID, env) error`

1. `sm.Set(ctx, KeyActorEnvelope, env)`; on error → `sm.Flush(ctx)` → return error.
2. `sm.Save(ctx)`; on error → `sm.Flush(ctx)` → return error.
3. On success → `EmitTransitionTrace(actorType, actorID, "SaveAtomic", ...)`. Neither failure branch
   emits a trace.

Exactly one key, exactly one `Set`, exactly one `Save`, exactly one `Flush` per failure. No
legacy-key translation.

### `LoadEnvelope[TCtrl, TDom](ctx, sm) (PersistedEnvelope[TCtrl, TDom], error)`

Returns a zero envelope when `Contains` reports the key absent. Never invents defaults beyond zero.

### Memory harness

`MemStateManager.Save` holds its staging lock across the entire commit and takes `m.mu` before the
backing-store lock, mirroring `cachedStateManager`. A failed `Save` returns the injected error with
staging untouched; only `Flush` clears staging, after which committed values are visible again.

## Outbox delivery

### `FlushHeadOutbox(ctx, mu, sm, actorID, initCtrl, initDom) error`

Both delivery entry points take the frozen `actorID` parameter but must act only as the runtime's
bound actor: an empty value means "the bound id", and any other value is compared with the bound id
and rejected with `ErrActorIDMismatch` **before** any state read, save, publish or reminder call, so
a caller can never register or cancel a reminder for a different instance than `sm` belongs to.

- Loads the envelope under `mu`.
- Empty outbox → unregister `AckReminderName` (when configured) → return.
- Applies `TransformOutgoing(ctrl, dom, head)` under `mu` before every send.
- `RelayPublisher != nil` → register reminder name, publish only the head.
- `RelayPublisher == nil && HasDaprClient` → register reminder name only.
- `RelayPublisher == nil && !HasDaprClient && Fallback.DeliverOutbox != nil` → loop:
  terminal verdict clears the head and continues; `ACK_RETRYABLE_ERROR` re-arms the reminder and exits.
- No transport at all → keep the row durable, arm the retry timer and return without error.

### `AckOutbox(ctx, mu, sm, actorID, initCtrl, initDom, req) (*protocol.AckOutboxResp, error)`

`directive := protocol.LookupOutboxTransition(cfg.Boundary, protocol.OutboxPendingAck, req.Verdict)`

| Condition | Result |
| :--- | :--- |
| `directive.ClearOutboxItem` and head match | Remove row, save, `Cleared=true`; if empty unregister reminder and `Empty=true`; else redeliver the new head and `Empty=false`. |
| `directive.ClearOutboxItem` and non-head match | Remove the row, save, `Cleared=true`, keep the unchanged head durable and dispatch nothing. |
| `directive.ClearOutboxItem` and no match (stale) | `Cleared=false`; no save, no dispatch, `Empty = len(outbox)==0`. |
| failed save while settling | Return the error; the flush discards staging so the queue and its head stay durable, and nothing is dispatched. |
| `!directive.ClearOutboxItem` | Row preserved; re-arm `AckReminderName` when outbox non-empty; `Cleared=false`. |

## Reminders

```
type ReminderScheduler interface {
    RegisterReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error
    UnregisterReminder(ctx context.Context, actorType, actorID, reminderName string) error
}
```

`AckReminderName == ""` disables register/unregister calls entirely. `AckRetryPeriod == 0` falls back
to `protocol.DefaultOutboxRetryPeriod`. The runtime always passes its own actor type and its bound
actor id (the caller-supplied `actorID` is validated against it, never forwarded), and an adapter must
scope registrations by `(actorType, actorID, reminderName)`: names such as
`merge-ack-retry` are per configuration and shared by every instance of the type, so a name-only key
would let one actor cancel another's timer.

## Loopback

```
type FallbackHandler struct {
    DeliverOutbox func(ctx context.Context, env protocol.OutboxEnvelope) protocol.AckVerdict
}
```

Used only when neither a relay publisher nor a Dapr client is configured.

## Trace

`EmitTransitionTrace(actorType, actorID, action string, fields ...any)`

- `!with_tla`: no-op, zero allocation.
- `with_tla`: one JSON object per line to `$SOFA_TLA_TRACE_FILE` (append) or stderr.
