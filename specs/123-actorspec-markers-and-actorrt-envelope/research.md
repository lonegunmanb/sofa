# Research: Slice 123 — actorspec markers and actorrt envelope runtime

## R1 — Why a separate marker package instead of plain interfaces in `contracts/actors`?

Design §3.1 freezes `Domain`/`Effects` as *marker* interfaces so `go/types` can identify a spec
interface with `types.Implements` without matching method names. The marker package must not import
`internal/actorrt` (runtime) or `internal/protocol`, otherwise the compile-time spec source would
drag the control plane into `contracts/actors` and break the "spec package is a static compile-time
input only" firewall. Conclusion: `actorspec` imports `cmp`, `time` and nothing else.

## R2 — Why is `SaveAtomic` a single key and not per-field keys?

Stage 7 outboxes already live in per-Actor structs. A single `"sofa:actor:envelope"` key with
`{control, domain, outbox}` lets one `SaveStateTransactionally` commit the whole turn atomically, so a
crash can never persist `Control` without the matching `Domain` or drop a queued outbox row. The
blueprint explicitly forbids legacy-key translation.

## R3 — Why must failure call `sm.Flush(ctx)`?

`daprhost.cachedStateManager` keeps staged values in `entries[stateName].value` and serves later
`Get`s from that cache before hitting Dapr. If `Save` fails and the staged value survives, the next
turn would observe state that was never durably committed. `Flush` is the only supported discard.

## R4 — The cold `opAdd` bug

`stageValueLocked` inserts a never-fetched key as `opAdd` with `rawBytes == nil`. The old `Flush`
coerced everything that was not `opRemove` to `opNone`, so `Contains` returned `true` (kind !=
opRemove) and `Get` hit `load`, which rejects empty raw bytes with `"state is not loaded"`. Deleting
the entry (and *not* adding it to `absent`) restores the cold-key invariant: the next read goes to
Dapr, finds nothing, and records absence correctly. The key must not be put in `absent` because a
direct `Set` may never have consulted remote state.

## R5 — Reminder re-arm parity with `MergeActor`

`merge_test.go` asserts that a `protocol.AckRetryableError` verdict re-arms the
`merge-ack-retry` reminder and that an empty outbox unregisters it. `AckReminderName` is therefore
configurable and empty for `ProcessRegistryActor`, whose periodic liveness reminder already calls
`FlushHeadOutbox`. `AckRetryPeriod` defaults to `protocol.DefaultOutboxRetryPeriod`.

## R6 — `TransformOutgoing` placement

It must run *under the caller's lock* reading the freshest `Control`/`Domain`, then be dispatched
outside the lock. This refreshes same-epoch fields such as `LatestTargetSHA` on every attempt
(including reminder-driven retries) without persisting a mutated copy of the outbox row.

## R7 — Where does the synchronous loopback live?

Legacy in-memory tests have no relay publisher and no Dapr client. The blueprint requires a builtin
synchronous loopback hook. A `FallbackHandler` struct with `DeliverOutbox func(...) protocol.AckVerdict`
keeps the documented nil check and lets tests return `AckAccepted` or `AckRetryableError`.

## R8 — Why stage the cache in `MemStateManager`?

A naive in-memory manager that writes straight to `committed` on `Set` would hide a missing
`sm.Flush` call. Keeping `staged` authoritative for reads exactly mirrors the Dapr cache, so
`TestSaveAtomic_FlushesStagedCacheOnSaveFailure` fails if the flush is removed.

## R9 — Trace format

NDJSON with one JSON object per transition keeps the `with_tla` tracer append-friendly and machine
parsable. Fields: `actor_type`, `actor_id`, `action`, plus `kv...` pairs placed under `fields` so the
schema stays stable. Trace is emitted only after `sm.Save` succeeds, so failed turns stay invisible.

## R10 — Thread-safety boundaries

`SaveAtomic` does not lock; callers hold `a.turnMu`. `FlushHeadOutbox`/`AckOutbox` take `mu` for the
state read/update and release it around network/RPC. `MemStateManager` guards its own maps so tests
can drive harness concurrency without races.
