# Plan: Slice 123 — `internal/actorspec` markers and `internal/actorrt` envelope runtime

**Feature**: `specs/123-actorspec-markers-and-actorrt-envelope/`
**Blueprint**: `docs/stage9/123-actorspec-markers-and-actorrt-envelope.md`

## Constitution Check

| Principle | How this slice complies |
| :--- | :--- |
| Pure domain stays transport-free | `actorspec` is standard-library only; `actorrt` holds transport adapters behind interfaces. |
| No hand-edited generated code | No generated file is touched; all new files are hand-written source. |
| Frozen skeleton contracts | Only `internal/actorspec`, `internal/actorrt`, `internal/daprhost/state_manager*.go` change. No other Actor, no `contracts/actors` importer. |
| Tests are mandatory | RED tests precede every implementation file. |
| Two-tier testing | All tests are Tier 1 (zero external process, no `daprd`); formal TLC stays in slice `126`. |
| Zero `082`–`093` coupling | No IM type imported or created. |

## File plan

| Op | Path | Purpose |
| :--- | :--- | :--- |
| Create | `internal/actorspec/markers.go` | Frozen marker interfaces, `Ctx`, `Eval`, `PinID`, container/logic primitives. |
| Create | `internal/actorrt/envelope.go` | Key constant, envelope, `ReminderEnvelope`, sentinels, `CloneDomain`, `SortedKeys`, `Set*`/`Seq*`/`Map*`. |
| Create | `internal/actorrt/runtime.go` | `Config`, `Runtime`, `LoadEnvelope`, `SaveAtomic` (+`Flush` on failure), `FlushHeadOutbox`, `AckOutbox`, fallback loopback. |
| Create | `internal/actorrt/mem_harness.go` | `MemStateManager`, `MemReminderScheduler`, `MemPublisher`, `MemHarness`, `SimulateDeactivate`. |
| Create | `internal/actorrt/trace_nop.go` | `//go:build !with_tla` no-op tracer. |
| Create | `internal/actorrt/trace_tla.go` | `//go:build with_tla` NDJSON tracer. |
| Create | `internal/actorrt/runtime_test.go` | Envelope/runtime/harness Tier 1 tests. |
| Create | `internal/actorrt/trace_tla_test.go` | `//go:build with_tla` tracer tests. |
| Modify | `internal/daprhost/state_manager.go` | Cold `opAdd` flush branch. |
| Modify | `internal/daprhost/state_manager_test.go` | Cold-key regression test. |

## Data flow

1. A generated Actor method acquires `a.turnMu`, calls `Runtime.LoadEnvelope`, applies a pure domain
   transition, and builds a `PersistedEnvelope{Control, Domain, Outbox}`.
2. `Runtime.SaveAtomic` issues `sm.Set(KeyActorEnvelope, env)` then `sm.Save`. Any error triggers
   `sm.Flush`, guaranteeing the next turn cannot read staged dirty bytes.
3. Outbox delivery calls `Runtime.FlushHeadOutbox`: refresh head via `TransformOutgoing`, dispatch
   through `relay.Publisher`, or loop the synchronous `Fallback`.
4. `Runtime.AckOutbox` reads the protocol table; clearing removes the `MessageID` row and redelivers,
   retryable re-arms `AckReminderName`.

## Decisions

- **D1** `SaveAtomic` is a free generic function taking `actorType`/`actorID` for tracing; the
  `Runtime` method binds them from config.
- **D2** Container operators in `actorrt` are pure (return new values); the mutation-shaped
  `actorspec.SetAdd`/`SetDel`/`MapSet` exist only for spec syntax and are never executed in
  production.
- **D3** `FlushHeadOutbox`/`AckOutbox` accept the caller's `*sync.Mutex` and `actorID` because the
  generated Actor owns turn-lock identity, matching the blueprint signature.
- **D4** The loopback `FallbackHandler` is a struct with a `DeliverOutbox` function field so the
  documented `Fallback.DeliverOutbox != nil` nil-check is exact.
- **D5** `MemStateManager` shares its committed backing store across `SimulateDeactivate` views to
  model a durable store while discarding the in-memory cache.
- **D6** The `with_tla` tracer writes to `SOFA_TLA_TRACE_FILE` when set, otherwise stderr, one JSON
  object per line.

## Complexity Tracking

No constitutional complexity exception is required. The slice adds two leaf packages and one local
bug fix.
