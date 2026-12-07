# Spec: Slice 123 — `internal/actorspec` markers and `internal/actorrt` envelope runtime

**Feature**: `specs/123-actorspec-markers-and-actorrt-envelope/`
**Blueprint**: `docs/stage9/123-actorspec-markers-and-actorrt-envelope.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md` §3.1, §4
**Depends on**: none (independent of `122`; touches no business Actor)

## 1. Problem statement

Stage 9 compiles one restricted Go source file per Actor into (a) idiomatic production Go and
(b) a TLA+ model. Both targets need two shared, dependency-light foundations that do not exist yet:

- A compile-time marker package (`internal/actorspec`) that lets a spec file express pure domain
  interfaces, external-effect interfaces, guards, single-flight orchestration, deterministic
  container primitives and pinned identifiers without pulling any runtime dependency into the
  spec source.
- A controlled runtime package (`internal/actorrt`) that implements the *single-key, single-save*
  persistence contract (`"sofa:actor:envelope"` holding `Control + Domain + Outbox`), a hard
  `sm.Flush(ctx)` on any failed save, deterministic container operators, configurable
  acknowledgement reminder / outgoing payload refresh, a loopback fallback for legacy in-memory
  tests, an in-memory harness that reproduces the Dapr cache's dirty-read hazard, and an optional
  NDJSON transition tracer.

Slice 123 also fixes a latent `internal/daprhost` defect: a cold-key `Set` followed by a failed
`Save` and then `Flush` leaves a zero-byte `opAdd` entry coerced to `opNone`, which makes a later
`Contains` report `true` and `Get` fail with `"state is not loaded"`.

## 2. User stories

- **US1 — Spec authors write plain Go**: as a spec author I declare `actorspec.Domain` /
  `actorspec.Effects` interfaces, guard with `Ctx.Require`, branch with `Eval`, pin immutable
  identifiers with `PinID`, and mutate containers with `Set*` / `Seq*` / `Map*`; the compiler later
  reads that AST and emits both production Go and TLA+.
- **US2 — Atomic envelope persistence**: as a generated Actor I call `SaveAtomic` once; the whole
  `Control + Domain + Outbox` envelope lands under a single state key, and any failure flushes the
  state manager cache so a later turn can never observe the failed turn's staged bytes.
- **US3 — Durable outbox parity**: as a migrated Actor I configure `AckReminderName`,
  `AckRetryPeriod`, `TransformOutgoing` and a loopback `Fallback`, and receive the existing
  `protocol.OutboxEnvelope` retry semantics (re-arm the reminder on `ACK_RETRYABLE_ERROR`,
  unregister when empty, refresh same-epoch payload fields before every redelivery).
- **US4 — Dependency-free tests**: as a test author I exercise the runtime against `MemStateManager`
  / `MemHarness` without `daprd`, including a simulated deactivate/reactivate and manually triggered
  reminders.
- **US5 — Traceable transitions**: as a formal-verification engineer I build with `-tags with_tla`
  and receive NDJSON state-transition lines; without the tag the tracer compiles to a no-op.

## 3. Functional requirements

- **FR-001** `internal/actorspec` exposes `Domain`, `Effects`, `Ctx` (`Require`, `BranchRequire`,
  `SingleFlight`, `Emit`, `WakeSelf`, `ScheduleReminder`, `CancelReminder`), `Eval`, `PinID`,
  `SetHas`, `SetLen`, `SetAdd`, `SetDel`, `SeqLen`, `SeqHas`, `SeqHead`, `SeqTail`, `SeqAppend`,
  `SeqPrepend`, `SeqRemove`, `MapGet`, `MapSet`, `Implies`, `OutboxEmpty` with the exact signatures
  frozen in design §3.1. In particular the mutating markers take a pointer and return nothing —
  `SetAdd[T cmp.Ordered](set *[]T, item T)`, `SetDel[T cmp.Ordered](set *[]T, item T)` and
  `MapSet[K cmp.Ordered, V any](m *map[K]V, key K, val V)` — so a spec can write
  `actorspec.MapSet(&ctrl.ClaimWorker, c, "none")`; only the read helpers and the copy-returning
  sequence helpers return a value.`
  A compile-time signature-contract test binds every marker to this exact shape.
- **FR-002** `internal/actorspec` imports only the Go standard library.
- **FR-003** `internal/actorrt` declares `KeyActorEnvelope = "sofa:actor:envelope"`, the
  `PersistedEnvelope[TCtrl, TDom]` JSON shape (`control`, `domain`, `outbox`), `ReminderEnvelope`,
  and the sentinels `ErrGuardRejected`, `ErrBranchContractViolation`, `ErrUndeclaredOutcome`.
- **FR-004** `CloneDomain` prefers `interface{ Clone() TDom }` and otherwise JSON round-trips.
- **FR-005** `SaveAtomic` performs exactly one `sm.Set` plus one `sm.Save` on the single envelope
  key; on *either* error it calls `sm.Flush(ctx)` and returns the error; only a successful save
  emits a transition trace.
- **FR-006** `FlushHeadOutbox` delivers only the queue head, refreshes it through
  `TransformOutgoing` under the caller lock before each send, unregisters `AckReminderName` when the
  queue is empty, registers it before a publisher dispatch, and drains via the synchronous
  `Fallback.DeliverOutbox` loop when no relay publisher and no Dapr client exist.
- **FR-007** `AckOutbox` uses `protocol.LookupOutboxTransition`; a clearing verdict removes the
  matching `MessageID`, saves once, unregisters the reminder when empty, and redelivers the new head;
  a retryable verdict re-arms the configured reminder.
- **FR-008** `MemStateManager` keeps `committed` and `staged` maps, serves `Get`/`Contains` from
  `staged` first, and holds its staging lock across the whole `Save` so no reader can observe a
  half-applied state or a false absence. A failed `Save` returns the error with staging untouched,
  keeping staged-first visibility until `Flush`; `Flush` clears staging so committed values become
  visible again.
- **FR-009** `MemStateManager.SimulateDeactivate` returns a fresh manager over the committed store
  with no staged bytes; `MemHarness` exposes manual reminder triggering, recording delivery and
  out-of-order publishing. `MemReminderScheduler` keys registrations by actor type, actor ID and
  reminder name, so the same configured name armed by two actors coexists and a cancellation only
  removes the owning actor's reminder.
- **FR-010** `EmitTransitionTrace` is a no-op without `-tags with_tla` and writes one JSON object per
  line with `-tags with_tla`. `SaveAtomic` emits a record only after a successful save, so a failed
  `Set` or `Save` produces no trace.
- **FR-011** `daprhost.cachedStateManager.Flush` deletes a cold `opAdd` entry with no raw bytes and
  must not mark it absent.
- **FR-012** No file under `internal/actor/`, `internal/protocol/`, `internal/server/` is modified.

## 4. Out of scope

- Spec parsing, validation and code generation (`124`–`126`).
- Migrating `MergeActor` / `ProcessRegistryActor` (`127`–`129`).
- Any `082`–`093` IM gateway type or suspended Stage 7 Track A artifact.

## 5. Success criteria

- `go test ./internal/actorspec/... ./internal/actorrt/... ./internal/daprhost/... -count=1` passes.
- `go test -tags with_tla ./internal/actorrt/... -count=1` passes.
- `go run ./scripts/check-go-quality.go` passes (gofmt + `go vet ./...` + `go test ./...`).
- `internal/actorspec` has zero non-standard-library imports and no importer inside `cmd/sofa`,
  `internal/server` or `internal/actor/*` production code.
