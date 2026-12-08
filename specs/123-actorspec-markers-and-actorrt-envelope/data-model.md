# Data model: Slice 123

## `internal/actorspec` (compile-time only)

| Symbol | Kind | Shape |
| :--- | :--- | :--- |
| `Domain` | interface | `IsActorDomain()` marker for lock-held pure computation. |
| `Effects` | interface | `IsActorEffects()` marker for lock-released slow I/O. |
| `Ctx` | struct | Empty receiver for `Require`, `BranchRequire`, `SingleFlight`, `Emit`, `WakeSelf`, `ScheduleReminder`, `CancelReminder`. |
| `Eval[TOut comparable]` | func | Identity; marks a finite domain outcome enum. |
| `PinID[T comparable]` | func | Identity; pins an immutable business key across a cut point. |
| `SetHas/SetLen[T cmp.Ordered]` | funcs `([]T, T) bool` / `([]T) int` | Ordered-unique set reads. |
| `SetAdd/SetDel[T cmp.Ordered]` | funcs `(*[]T, T)` | In-place ordered set writes; no return value. |
| `SeqLen/SeqHas/SeqHead/SeqTail/SeqAppend/SeqPrepend/SeqRemove[T comparable]` | funcs | Bounded FIFO semantics over `[]T`. |
| `MapGet[K cmp.Ordered, V any]` | func `(map[K]V, K) V` | Finite-domain map read. |
| `MapSet[K cmp.Ordered, V any]` | func `(*map[K]V, K, V)` | In-place map write marker; no return value. |
| `Implies`, `OutboxEmpty` | funcs | Logic helpers for `Inv_*` / `Live_*`. |

## `internal/actorrt`

### `PersistedEnvelope[TCtrl, TDom]`

| Field | JSON | Meaning |
| :--- | :--- | :--- |
| `Control TCtrl` | `control` | Generated state-machine control block (phase, counters, queues). |
| `Domain TDom` | `domain` | Pure domain data owned by `domain/` methods. |
| `Outbox []protocol.OutboxEnvelope` | `outbox,omitempty` | Ordered FIFO of pending deliveries. |

Stored under the single key `sofa:actor:envelope`.

### `ReminderEnvelope`

| Field | JSON | Meaning |
| :--- | :--- | :--- |
| `Name string` | `name` | Reminder name (e.g. `merge-ack-retry`). |
| `ActorType string` | `actor_type` | Target actor type. |
| `ActorID string` | `actor_id` | Target actor id. |
| `DueTime time.Time` | `due_time` | Next due instant. |
| `Period time.Duration` | `period,omitempty` | Repeat period, if any. |

### `Config[TCtrl, TDom]`

| Field | Type | Meaning |
| :--- | :--- | :--- |
| `ActorType` | `string` | Actor type used for tracing and reminder registration. |
| `Boundary` | `protocol.HandoffBoundary` | Outbox boundary for table lookups. |
| `AckReminderName` | `string` | `""` disables a dedicated ack timer. |
| `AckRetryPeriod` | `time.Duration` | Retry cadence; zero means protocol default. |
| `ReminderScheduler` | `ReminderScheduler` | Optional reminder adapter. |
| `RelayPublisher` | `relay.Publisher` | Optional relay outbox publisher. |
| `HasDaprClient` | `bool` | True when a real Dapr client dispatches outboxes. |
| `TransformOutgoing` | `func(TCtrl, TDom, protocol.OutboxEnvelope) protocol.OutboxEnvelope` | Pre-send payload refresh. |
| `Fallback` | `FallbackHandler` | Synchronous loopback used by in-memory tests. |

### Mem harness

| Type | State | Behaviour |
| :--- | :--- | :--- |
| `MemStateManager` | `committed`, `staged`, `removed`, `FailNextSave` | Staged-first reads; `Save` holds the staging lock across the whole commit; a failed `Save` keeps staging intact; `Flush` clears staging only, restoring committed visibility. |
| `MemReminderScheduler` | `registered map[reminderKey]MemReminder`, `unregistered`, `triggered` | Implements `ReminderScheduler`; `reminderKey{actorType, actorID, name}` keeps same-name reminders of different actors independent. |
| `MemPublisher` | `published` | Implements `relay.Publisher`; records envelopes for assertion. |
| `MemHarness` | combo | Provides state manager, scheduler, publisher, loopback, and out-of-order replay. |

### Errors

`ErrGuardRejected`, `ErrBranchContractViolation`, `ErrUndeclaredOutcome` are compared with
`errors.Is` by generated code.
