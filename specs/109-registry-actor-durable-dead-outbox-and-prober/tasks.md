# Tasks: slice 109 — durable dead outbox + fenced out-of-turn probing

**Feature**: `specs/109-registry-actor-durable-dead-outbox-and-prober/`

Legend: `[x]` done. TDD order: every test task precedes its implementation task.

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (H1/H4/P1-4 problem, operator stories, acceptance, invariants INV-1..INV-5).
- [x] T002 Author `plan.md` with Constitution Check (I–VI PASS) and the dual-mode matrix.
- [x] T003 Author `research.md` (Dapr turn lock, `daprDeadNotifier`, `ReminderCall`, `saveState`, verdict table, fence rationale).
- [x] T004 Author `data-model.md` (structs, deterministic MessageID, transitions, fence table, grace formula).
- [x] T005 Author `contracts/registry-dead-outbox-and-prober.md` (envelope JSON, `AckOutbox`, fence rules, grace).
- [x] T006 Author `quickstart.md` (focused RED/GREEN + full gates).
- [x] T007 Author `tasks.md` (this file).

## Phase 2 — RED: failing tests before production edits

- [x] T008 Append `TestProcessRegistryActor_DeadWorkerOutboxSurvivesRestartAndSettlesViaAckOutbox` (relay publisher stub, restart on same `StateManager`, `AckOutbox` settle).
- [x] T009 Append `TestProcessRegistryActor_ProbeNoncePreventsDoubleFailureOnOverlappingOrRetriedReport` (grace skip + retransmitted report fence).
- [x] T010 Append `TestProcessRegistryActor_AsyncProbeDispatcherDoesNotBlockAllocateSlotAndHonorsFreshHeartbeat` (in-flight probe, `<5ms` claim, fresh heartbeat wins).
- [x] T011 Run focused tests and record RED (compile failures for the new symbols).

RED evidence (`go test ./internal/actor/registry/ -run 'TestProcessRegistryActor_(DeadWorkerOutboxSurvivesRestartAndSettlesViaAckOutbox|ProbeNoncePreventsDoubleFailureOnOverlappingOrRetriedReport|AsyncProbeDispatcherDoesNotBlockAllocateSlotAndHonorsFreshHeartbeat)' -count=1`):

```
internal/actor/registry/registry_test.go:1630:84: undefined: registry.PendingDeadNotice
internal/actor/registry/registry_test.go:1639:30: undefined: registry.PendingDeadNotice
internal/actor/registry/registry_test.go:1693:3: unknown field RelayPublisher in struct literal of type registry.Options
internal/actor/registry/registry_test.go:1735:12: undefined: registry.PendingDeadMessageID
internal/actor/registry/registry_test.go:1752:25: rebuilt.AckOutbox undefined (type *registry.ProcessRegistryActor has no field or method AckOutbox)
internal/actor/registry/registry_test.go:1765:22: rebuilt.AckOutbox undefined (type *registry.ProcessRegistryActor has no field or method AckOutbox)
internal/actor/registry/registry_test.go:1792:26: undefined: registry.ProbeTargetSnapshot
internal/actor/registry/registry_test.go:1793:40: undefined: registry.ProbeTargetSnapshot
internal/actor/registry/registry_test.go:1809:3: unknown field ProbeDispatcher in struct literal of type registry.Options
internal/actor/registry/registry_test.go:1831:19: undefined: registry.ProbeResultItem
internal/actor/registry/registry_test.go:1831:19: too many errors
FAIL	github.com/lonegunmanb/sofa/internal/actor/registry [build failed]
```

## Phase 3 — Green: minimal implementation

- [x] T012 `types.go`: add `ProcessRecord.ProbeNonce/ProbeDispatchedAt`, `PendingDeadNotice`, `ProbeTargetSnapshot`, `ProbeResultItem`, `ReportProbeResultsReq/Resp`, `PendingDeadMessageID`.
- [x] T013 `actor.go`: add `persistedRegistryState.PendingDeadAcks` + `slices.Clone` in `clone()`.
- [x] T014 `actor.go`: add `Options.RelayPublisher relay.Publisher`, `Options.ProbeDispatcher func([]ProbeTargetSnapshot)`, actor fields + nil-safe constructor wiring.
- [x] T015 `actor.go`: `Heartbeat` accepted path bumps `ProbeNonce` and clears `ProbeDispatchedAt`.
- [x] T016 `actor.go`: `ReminderCall` out-of-turn target collection with `probeInFlightGrace`, persisted nonce, fallback republish, non-blocking dispatch.
- [x] T017 `actor.go`: `ReportProbeResults` with status/freshness/nonce fences, healthy restore, threshold DEAD + outbox append.
- [x] T018 `actor.go`: `AckOutbox` using `protocol.LookupOutboxTransition`.
- [x] T019 `actor.go`: `publishPendingDeadAcksAsync` head-only envelope publish.
- [x] T020 `actor.go`: shared `applyProbeOutcomeLocked` + `appendPendingDeadAckLocked` helpers; legacy sync loop and `DeadNotifier` preserved.
- [x] T021 Re-run focused tests → GREEN.

## Phase 4 — Refactor & gates

- [x] T022 `gofmt -l .` (empty).
- [x] T023 `go vet ./...` (clean).
- [x] T024 `go test ./internal/actor/registry/... ./internal/actor/relay/... ./internal/protocol/... -count=1`.
- [x] T025 `go test ./... -count=1` (full Tier 1).
- [x] T026 Confirm `internal/actor/node` and `internal/actor/run` untouched; no git commands run by the agent.

## Phase 5 — QC-002 rework: full ACK verdict coverage

- [x] T027 (test) `TestProcessRegistryActor_AckOutboxSettlesEveryVerdict` — table-driven over
  `ACK_ACCEPTED`, `ACK_DUPLICATE_NO_OP`, `ACK_STALE_OR_DELETED` (all `Cleared && Empty`, durable item deleted)
  and `ACK_RETRYABLE_ERROR` (`!Cleared && !Empty`, durable item retained with the same `MessageID`).
- [x] T028 (test) `TestProcessRegistryActor_AckOutboxRetryableThenAcceptedSettles` — retryable no-op followed by a
  republish on the next `ReminderCall` (publish-error retry), then a settled verdict clears the item.
- [x] T029 (impl) no production change required: `AckOutbox` already routes every verdict through
  `protocol.LookupOutboxTransition(BoundaryRegistryToOwner, OutboxPendingAck, verdict)`.
- [x] T030 Re-run focused tests, `registry`/`relay`/`protocol`, `gofmt`, `go vet ./...` and full `go test ./... -count=1`.

### QC-002 RED evidence (mutation check proving the new tests are not vacuous)

Temporarily narrowing `AckOutbox` to `directive.ClearOutboxItem && req.Verdict == protocol.AckAccepted`
(change since reverted) produced:

```
--- FAIL: TestProcessRegistryActor_AckOutboxSettlesEveryVerdict/duplicate_no-op_clears_the_notice
    Messages: verdict ACK_DUPLICATE_NO_OP must delete the durable notice
--- FAIL: TestProcessRegistryActor_AckOutboxSettlesEveryVerdict/stale_or_deleted_clears_the_notice
FAIL	github.com/lonegunmanb/sofa/internal/actor/registry	0.019s
```

With the implementation restored: `ok github.com/lonegunmanb/sofa/internal/actor/registry 0.011s`.

## Gate evidence

Focused GREEN (`registry` package, `-count=1`):

```
ok  	github.com/lonegunmanb/sofa/internal/actor/registry	0.085s
```

Timing test stability (`-run ...AsyncProbeDispatcher... -count=20`): `ok 0.011s`.

G1 `gofmt -l .` → no output.

G2 `go vet ./...` → exit code `0`, no output.

G3 `go test ./internal/actor/registry/... ./internal/actor/relay/... ./internal/protocol/... -count=1`

```
ok  	github.com/lonegunmanb/sofa/internal/actor/registry	0.071s
ok  	github.com/lonegunmanb/sofa/internal/actor/relay	0.114s
ok  	github.com/lonegunmanb/sofa/internal/protocol	0.088s
```

G4 `go test ./... -count=1` → all packages `ok` (exit code `0`), including
`internal/actor/node` `ok 1.330s` and `internal/actor/run` `ok 2.244s`.

Post-QC-002 re-run: `TestProcessRegistryActor_AckOutbox*` `ok 0.021s`;
`registry/relay/protocol` `ok 0.074s / 0.106s / 0.084s`; `gofmt -l .` empty; `go vet ./...` clean;
full `go test ./... -count=1` produced no failures.

G5 Changed files: `internal/actor/registry/types.go`, `internal/actor/registry/actor.go`,
`internal/actor/registry/registry_test.go`, plus this `specs/109-…/` directory.
`internal/actor/node` and `internal/actor/run` untouched; `go.mod`/`go.sum` unchanged;
no git command was executed by the agent.
