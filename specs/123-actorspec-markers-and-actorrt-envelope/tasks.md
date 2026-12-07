# Tasks — 123 `internal/actorspec` markers, `internal/actorrt` envelope runtime & `daprhost` cold-key `Flush` fix

Strict Red → Green → Refactor. Tests are never optional; every story lists failing
test tasks before implementation tasks. All tasks below are complete.

## Phase 1 — Red: prove the defects

- [x] T001 Write `TestCachedStateManager_ColdOpAddSaveFailureFlushDoesNotWedgeGet` in `internal/daprhost/state_manager_test.go`: cold key `Set` → `Save` error → `Flush` → `Contains` must return `false, nil` and a follow-up `Get` must not fail with "state is not loaded".
- [x] T002 Run the test and confirm it fails for the expected reason (cold key remains staged as `opAdd`, `Contains` returns `true` after `Flush`).
- [x] T003 Write `internal/actorrt/runtime_test.go` covering: single-key `SaveAtomic` round-trip, staged-cache flush on `Save` failure, flush on `Set` failure, `CloneDomain` method-then-JSON dispatch, pure container primitives, `AckOutbox` retryable-verdict reminder re-arm/unregister, outbox head re-delivery, `TransformOutgoing` payload refresh, `SimulateDeactivate` state preservation, `MemHarness` out-of-order delivery reversal and reminder triggering.
- [x] T004 Write `internal/actorrt/trace_tla_test.go` under `//go:build with_tla` asserting `EmitTransitionTrace` appends NDJSON records carrying `actor_type`, `actor_id`, `action` and a `fields` object.
- [x] T005 Run the actorrt tests and confirm they fail because no implementation exists (`build constraints exclude all Go files`).

RED evidence captured:

```
# before implementation
internal/actorrt  build constraints exclude all Go files
--- FAIL: TestCachedStateManager_ColdOpAddSaveFailureFlushDoesNotWedgeGet
    Contains after Flush: Should be false
```

## Phase 2 — Green: implement

- [x] T006 Create `internal/actorspec/markers.go`: frozen `Domain`/`Effects` markers, `Ctx` (`Require`, `BranchRequire`, `SingleFlight`, `Emit`, `WakeSelf`, `ScheduleReminder`, `CancelReminder`), `Eval`, `PinID`, `Set*`/`Seq*`/`Map*`, `Implies`, `OutboxEmpty` — `cmp.Ordered`-unified element types.
- [x] T007 Create `internal/actorrt/envelope.go`: `KeyActorEnvelope = "sofa:actor:envelope"`, `ErrGuardRejected`/`ErrBranchContractViolation`/`ErrUndeclaredOutcome`, `PersistedEnvelope[TCtrl, TDom]`, `ReminderEnvelope`, `CloneDomain`, `SortedKeys`, pure `Set*`/`Seq*`/`Map*` operators.
- [x] T008 Create `internal/actorrt/runtime.go`: `ReminderScheduler`, `FallbackHandler`, `Config` (incl. `AckReminderName`, `AckRetryPeriod`, `TransformOutgoing`), `Runtime`, free `LoadEnvelope`/`SaveAtomic`, `FlushHeadOutbox`, `AckOutbox`, loopback fallback drain.
- [x] T009 Enforce the iron rule in `SaveAtomic`: on `Set` or `Save` error call `sm.Flush(ctx)` and return the error, so the failed turn can never leak staged state.
- [x] T010 Create `internal/actorrt/mem_harness.go`: `MemStateManager` (staged-first `Get`/`Contains`, `FailNextSave`, `FailNextSet`, `SimulateDeactivate`, `Keys`), `MemReminderScheduler`, `MemPublisher`, `MemHarness`.
- [x] T011 Create `internal/actorrt/trace_nop.go` (`//go:build !with_tla`) and `internal/actorrt/trace_tla.go` (`//go:build with_tla`) with a shared `EmitTransitionTrace` signature; NDJSON to `$SOFA_TLA_TRACE_FILE` (append) or stderr under a mutex.
- [x] T012 Fix `cachedStateManager.Flush` in `internal/daprhost/state_manager.go`: drop `opAdd` entries with `len(rawBytes) == 0` without recording them as absent, so a later cold read still fetches remote state.
- [x] T013 Run `gofmt -w ./internal/actorspec ./internal/actorrt ./internal/daprhost`, `go vet` on the three packages; resolve unused imports (`time`, `protocol`).

## Phase 3 — Refactor & verify

- [x] T014 `go test -v ./internal/daprhost/... ./internal/actorspec/... ./internal/actorrt/... -count=1` — 13 actorrt tests pass, daprhost regression passes.
- [x] T015 `go test -v -tags with_tla ./internal/actorrt/... -count=1` — `TestWithTLATrace_EmitsNDJSONTransitions` passes.
- [x] T016 `go test ./... -count=1` — whole repository green.
- [x] T017 `go run ./scripts/check-go-quality.go` — gofmt, `go vet ./...`, full test suite all clean.
- [x] T018 Guardrail audit: no `internal/actor/*`, `internal/protocol/*`, `internal/server/*`, `cmd/sofa/*` or `contracts/actors/*` modifications; no hand edits to `*.gen.go` / `*.tla` / `*.cfg`; zero external dependencies added (stdlib only).
- [x] T019 Write `/.sofa/artifacts/summary.md`.

## Phase 4 — QC round-1 repairs (Red first, then Green)

- [x] T020 FR-001 / QC-001: restore the frozen `actorspec.MapSet[K cmp.Ordered, V any](m *map[K]V, key K, val V)` marker signature (pointer, no return) and keep `actorrt.MapSet` as the separate copy-returning runtime primitive.
- [x] T021 Add `internal/actorspec/markers_test.go` — compile-time signature assertions for every frozen marker/method plus behaviour proofs (`Set`/`Seq` primitives, `MapSet` marker stays behaviour-free). Red: pointer-form call did not compile.
- [x] T022 FR-008 / QC-002: make `MemStateManager.Save` atomic — staging lock held across the whole commit, `m.mu` → `backing.mu` lock order, failed Save returns the injected error with staging untouched (staged-first visibility preserved), staging cleared only after the commit.
- [x] T023 QC-003: key `MemReminderScheduler` registrations by `reminderKey{actorType, actorID, name}`; `UnregisterReminder` honours both identity parameters. Add `RegisteredFor`/`ReminderFor`/`TriggerReminderFor`/`Triggered` with `actorType/actorID/name` qualified reporting.
- [x] T024 FR-004/FR-005/FR-011 / QC-004: rewrite persistence tests with an `observingStateManager` wrapper asserting exact `Set`/`Save`/`Flush` counts, pre-staged bytes for the Set-failure flush path, repeated-commit still one Set + one Save, nested-container JSON deep-clone isolation, and a `with_tla` no-trace-on-failure test.
- [x] T025 QC-004 (daprhost): add `TestCachedStateManager_ColdOpAddFlushRefetchesExistingRemoteValue` — pre-seeded remote value, asserts the post-`Flush` read refetches and returns the remote value, so wrongly recording the key as absent cannot pass.
- [x] T026 FR-006/FR-007 / QC-005: add `outbox_test.go` with a real in-memory state manager plus recording scheduler/publisher — multi-row loopback FIFO drain, retryable verdict re-arm with custom cadence, `HasDaprClient` suppression, disabled reminder, register-before-publish ordering, default vs custom `AckRetryPeriod`, stale ack ignored, non-head ack cleared without dispatch, and failed ack save preserving the head and suppressing dispatch.
- [x] T027 Add `mem_harness_test.go` for harness atomicity and reminder scoping (failed Save keeps staged visible until `Flush`, `Flush` restores committed values, unregistering one actor leaves a same-name reminder armed and triggerable).
- [x] T028 Re-run T014–T017 plus mutation checks (un-conditionally skipping `sm.Flush` on the Set-error branch, and emitting a trace before the failure branches, each fail the corresponding test).

## Phase 5 — QC round-2 repairs (Red first, then Green)

- [x] T029 QC-006: add `ErrActorIDMismatch` and `boundActor(actorID)` to `Runtime`; an empty argument means the bound id and any other value must equal `r.actorID`, rejected before any state or transport work. Red: `TestAckOutbox_ReminderOwnerIsTheBoundActor` returned `nil` instead of the sentinel.
- [x] T030 QC-006: drop the `actorID` parameter from `registerAckReminder` / `unregisterAckReminder` / `drainFallback` so the reminder owner is always `r.actorID`; pass `r.actorID` on the internal `AckOutbox -> FlushHeadOutbox` call. Two runtimes sharing one scheduler prove neither can register or cancel the other's same-name reminder.
- [x] T031 QC-005: add `TestAckOutbox_EmptyAckReminderNameNeverCancelsReminder` — persist one row with `AckReminderName` unset, flush, then acknowledge so the queue empties; `UnregisterReminder` is never called, so removing the empty-name guard fails.
- [x] T032 QC-005: wrap every acknowledgement test's state manager in `observingStateManager` (with `reset()`) and assert exact `Set`/`Save`/`Flush` counts — stale -> 0/0/0, non-head -> 1/1/0, head clear on a two-row queue -> 1/1/0 with exactly one dispatch, injected save failure -> 1/1/1 with the head preserved.
- [x] T033 QC-007: add the unexported `beforeCommit` hook to `MemStateManager.Save`, invoked while `m.mu` is held and before `backing.mu`, and `mem_harness_internal_test.go` (package `actorrt`) that holds the backing mutex and proves `m.mu.TryLock()` fails inside the commit, a concurrent `Set` blocks and lands in fresh staging, and `Flush` keeps committed state.
- [x] T034 QC-008: seed two rows in `TestFlushHeadOutbox_RegistersReminderBeforePublish` and assert only the head is published in FIFO order.
- [x] T035 QC-008: add `lockProbePublisher` (TryLock probes in the transform and transport callbacks) and `TestFlushHeadOutbox_TransformRunsUnderLockAndPublishAfterUnlock` proving `TransformOutgoing` runs under the turn lock and the external publish runs after unlock.
- [x] T036 QC-008: add `TestFlushHeadOutbox_NoTransportKeepsQueueDurableAndArmsReminder` — a nonempty queue with no publisher, no Dapr client and no fallback stays durable across `SimulateDeactivate` in FIFO order with the configured retry period armed.
- [x] T037 QC-009: rewrite `TestContainerPrimitives_ArePureAndDeterministic` per design section 3.2 — spare-capacity inputs, retained inputs, returned slices/maps mutated afterwards, `assert.NotSame` on the `SeqTail` backing element, `MapSet` non-mutation and no aliasing.
- [x] T038 Mutation-verify every round-2 assertion and revert immediately: dropped fence -> owner test FAIL; publish all rows -> register-before-publish FAIL; no-transport cancels -> durability/timer FAIL; transform after unlock -> lock test FAIL; `if true` instead of `if cleared` -> stale-ack FAIL; `SetInsert` in place and `SeqTail` alias -> purity test FAIL; hook before `m.mu.Lock()` -> commit-lock test FAIL.
- [x] T039 QC-010: correct `/.sofa/artifacts/summary.md` — tagged `internal/actorrt` count is 33 top-level tests (31 default + 2 `with_tla`), every quoted test name matches a real function, and the round-1 table is described as accepted for repair then closed RESOLVED after mutation verification. Also record the bound-actor fence in `contracts/actorrt-envelope.md`.

## Verification log

```
$ go test -v ./internal/daprhost/... ./internal/actorspec/... ./internal/actorrt/... -count=1
--- PASS: TestSaveAtomic_UsesSingleEnvelopeKeyAndRoundTrips
--- PASS: TestSaveAtomic_FlushesStagedCacheOnSaveFailure
--- PASS: TestSaveAtomic_FlushesWhenSetFails
--- PASS: TestCloneDomain_PrefersCloneMethodThenJSON
--- PASS: TestContainerPrimitives_ArePureAndDeterministic
--- PASS: TestAckOutbox_RetryableVerdictReArmsCustomReminderAndEmptyUnregisters
--- PASS: TestAckOutbox_RedeliversNewHeadAfterClearingHead
--- PASS: TestFlushHeadOutbox_TransformOutgoingRefreshesHeadPayload
--- PASS: TestFlushHeadOutbox_UnregistersReminderWhenEmpty
--- PASS: TestSimulateDeactivate_PreservesCommittedState
--- PASS: TestMemHarness_OutOfOrderDeliveriesReversesPublishedOrder
--- PASS: TestMemHarness_TriggerReminderRecordsRegistration
ok  github.com/lonegunmanb/sofa/internal/daprhost
ok  github.com/lonegunmanb/sofa/internal/actorrt

$ go test -tags with_tla ./internal/actorrt/... -count=1
--- PASS: TestWithTLATrace_EmitsNDJSONTransitions

$ go run ./scripts/check-go-quality.go
(clean)
```
