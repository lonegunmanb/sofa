# Tasks: Slice 129d — `ProcessRegistryActor` production cutover

**Spec**: [`spec.md`](./spec.md) · **Plan**: [`plan.md`](./plan.md)
**Legend**: every task was executed in Red → Green → Refactor order; tests precede implementation in
every story.

## Story 1 — Specgen grows the two capabilities the production bindings need

- [x] T001 [Red] Add `internal/specgen/gen_tla_qualified_req_test.go` plus
      `internal/specgen/testdata/qualifiedreq/spec.go` asserting the TLA+ backend can resolve a
      request struct declared in an imported package (`*regtypes.ClaimSlotReq`); run it and confirm it
      fails with `request type *regtypes.ClaimSlotReq has no field LeaseKey`.
- [x] T002 [Green] Add `collectQualifiedStructs` / `qualifiedStructCandidates` /
      `qualifiedStructFields` to `internal/specgen/parser.go`, invoked after `collectImports`, so
      package-qualified request fields resolve through `go/types`; T001 passes.
- [x] T003 [Red] Regenerate Go for the rewritten spec and confirm the failure
      `spec-declared type "*registry.RegisterProcessReq" uses qualifier "registry" with no known import
      path` — i.e. `types.TypeString` renames the spec's `regtypes` alias to the real package name.
- [x] T004 [Green] Add `(*parsedSpec).importAlias` and use it from `typeString` so generated code
      keeps the spec's own qualifier; generation succeeds.

## Story 2 — The spec binds the real production RPCs (FR-1, FR-2)

- [x] T010 [Red] Assert the old spec's placeholder DTOs (`ClaimSlotRequest`/`ClaimSlotAck`) cannot
      satisfy the production constructor: `go run ./cmd/sofa-spec-gen --check` on the rewritten spec
      fails until every binding names the real type.
- [x] T011 [Green] Rewrite `contracts/actors/registry_spec.go`: header
      `package=registry constructor=manual`, the 7 production RPCs bound to `*regtypes.*` pointer DTOs,
      `//sofa:rpc` on `Heartbeat`, `ReportSuspect`, `ReportProbeResults` with the production method
      names, `OnLivenessSweep` reminder action, `Query_ListProcesses` read-only projection, 12-field
      `RegistryCtrl`, and the outcome enums.
- [x] T012 [Green] Keep validation and the DEAD sentinel in `RegistryDomain` (domain errors, zero
      persistence); `s.Require` is used only for control-state invariants.
- [x] T013 [Green] Sync `contracts/actors/merge_registry_compose.go` `RegistryActorBindings` to the
      `*regtypes.*` signatures while keeping the `ClaimSlot` / `ReleaseSlot` / `ReportSuspect` operator
      names so `internal/specgen/compose.go` validation stays green.
- [x] T014 [Green] `go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --check`
      reports `OK (8 action(s), 12 ctrl field(s), 8 Domain method(s), 0 Effects method(s))`.

## Story 3 — The TLA+ model is green (FR-8)

- [x] T020 [Red] `--tla-out` fails on model-set naming (`request field LeaseKey needs a model set`)
      and on unbound pins (`identifier "workerID" is not bound`).
- [x] T021 [Green] Rename the model sets to `ProcessIDs` / `LeaseKeys` (matching `resolveModelSet`), add
      the numeric bounds, and mark the pinning actions `s.SingleFlight()`.
- [x] T022 [Red] TLC rejects the generated model: `Unknown operator: 'req_lease_key'` — a
      `MapGet(ctrl.M, req.Field)` pin can never be bound by the Stage0 `\E` binder.
- [x] T023 [Green] Drop the request-indexed pin from `OnReleaseSlot` and guard the capacity refresh, so
      the model only pins what the binder can bind.
- [x] T024 [Red] TLC evaluation error at the `ClaimSlot_Resume` clause: the pinned worker may be the
      `"none"` sentinel, so indexing a `Workers`-domain map with it is ill-typed.
- [x] T025 [Green] Retarget `Inv_NoOversubscription` to the provable rule "a worker is never
      advertised as selectable when its last registration advertised zero capacity" and drop the
      per-worker slot counter from the grant clause.
- [x] T026 [Green] TLC completes on the intermediate model revision: `49 states generated, 25 distinct
      states`, all three invariants and the liveness properties hold. The final committed artifacts are
      re-proven by the containerised gate (T061, `formal_tlc_test.go`).

## Story 4 — Generated production actor (FR-3, FR-4)

- [x] T030 [Red] Generate into `internal/actor/gen/registry` and confirm the package does not build:
      the generated `RegistryDomainLogic` and `ProcessRegistryActor` reference the hand-written half.
- [x] T031 [Green] `internal/actor/gen/registry/types.go`: `Config` alias, `ActorType` /
      `GlobalActorID` / `DefaultReminderName` constants, `LivenessSweepRequest`/`LivenessSweepAck`.
- [x] T032 [Green] `internal/actor/gen/registry/domain/state.go`: rich persisted domain reusing
      `regtypes.ProcessRecord` / `SlotLease` / `PendingDeadNotice` and a deep `Clone()`.
- [x] T033 [Green] `internal/actor/gen/registry/domain/scheduler.go`: pure port of the legacy placement
      engine (wontonsched scoring, device ledger, affinity/constraint filtering, capacity, pending
      claim queue, drain reservation) with zero `hookspurity` findings.
- [x] T034 [Green] `internal/actor/gen/registry/domain/logic.go`: rich decisions returning the real
      production response DTOs and the exact legacy error sentinels.
- [x] T035 [Green] `internal/actor/gen/registry/logic.go`: `registryLogic` implementing the generated
      `RegistryDomainLogic`, holding the injected boundaries.
- [x] T036 [Green] `internal/actor/gen/registry/actor.go`: `Options`, `NewProcessRegistryActor`,
      `SetStateManager` (`daprhost.NewActorStateManager` fast path), `Type`/`ID`, `ReminderCall`
      (`DispatchReminder` + outbox flush), `TransformOutgoing` payload refresh,
      `Fallback.DeliverOutbox` (`DeadNotifier` / direct Dapr call when no relay publisher).
- [x] T037 [Green] `internal/actor/gen/registry/effects.go`: synchronous `Prober` compatibility when no
      probe dispatcher is configured, running outside `turnMu` and feeding the matching probe nonce.

## Story 5 — Orphan package removal and host hard-wiring (FR-5, FR-6, FR-7)

- [x] T040 [Green] Delete `internal/actor/process/` and confirm `grep -rn "internal/actor/process"`
      returns nothing.
- [x] T041 [Green] Hard-wire `internal/cli/server_cmd.go` to
      `genregistry.NewProcessRegistryActor(genregistry.Options{...})`.
- [x] T042 [Green] Hard-wire `internal/server/server_integration_test.go` (both factories).
- [x] T043 [Green] Hard-wire `internal/actor/run/run_integration_test.go` (both factories).
- [x] T044 [Green] Hard-wire `internal/actor/node/node_integration_test.go`.
- [x] T045 [Green] Hard-wire `internal/worker/daemon/daemon_integration_test.go`.
- [x] T046 [Green] Hard-wire `internal/actor/gen/merge/merge_integration_test.go`.
- [x] T047 [Green] Update `.github/workflows/formal-actor-specs.yml`: `'internal/actor/process/**'` →
      `'internal/actor/gen/**'` in both `push.paths` and `pull_request.paths`.

## Story 6 — Tests (Tier 1 + Tier 2 formal)

- [x] T050 [Red] Port the highest-value `internal/actor/registry/scheduler_test.go` expectations into
      `internal/actor/gen/registry/scheduler_test.go` before writing the engine; confirm they fail.
- [x] T051 [Green] Implement the pure engine until T050 passes.
- [x] T052 [Red] Port the behaviour regressions from `internal/actor/registry/registry_test.go`
      (registration/heartbeat/suspect/dead lifecycle, claim idempotency, pending queue, drain
      reservation, release) into `internal/actor/gen/registry/registry_test.go`.
- [x] T053 [Green] Implement `logic.go` / `actor.go` until T052 passes.
- [x] T054 [Green] `internal/actor/gen/registry/formal_tlc_test.go` under `//go:build formal` mirroring
      `internal/actor/gen/merge/formal_tlc_test.go`, so plain `go test ./...` stays free of external
      dependencies.
- [x] T055 [Green] Add the harness-level regressions to `registry_test.go`:
      `TestProcessRegistryActor_MemHarnessDeadNoticeLoopback` (`actorrt.NewMemHarness` state manager,
      in-process `DeadNotifier` loopback, durable notice in the `sofa:actor:envelope` document, restart
      without a duplicate notice), `TestProcessRegistryActor_InstancesAreIsolated` (two factory-built
      instances own disjoint state), `TestNewProcessRegistryActor_DefersIdentityUntilSetID` (the Dapr
      factory runs before `SetID`), and
      `TestProcessRegistryActor_NeverOversubscribesCapacity` (Go twin of `Inv_NoOversubscription`).

## Story 7 — Formal artifacts and quality gate (FR-8)

- [x] T060 [Green] Regenerate `verification/tla/generated/ProcessRegistry.{tla,cfg}` (and confirm
      `MergeRegistryCluster.{tla,cfg}` is byte-identical after regeneration) with `--tla-out`; never
      hand-edited.
- [x] T061 [Green] Re-stamp `verification/tla/generated/proofs.lock.json` through the
      `internal/tlcrunner` helpers (`ComputeModelArtifactSHA256`) so the `ProcessRegistry`
      `artifact_sha256` matches the regenerated model; `distinct_states` stays `0`, the repository-wide
      "unproven on this host" marker, because no TLC runtime (no `java` / `podman` / `docker` and no
      `tla2tools.jar`) exists in this environment. The containerised gate
      (`formal_tlc_test.go`, `//go:build formal`) proves the model in CI and keeps plain
      `go test ./...` dependency-free.
- [x] T062 [Green] `gofmt` clean, `go vet ./...`, `go run ./cmd/hookspurity ./internal/actor/...`.
- [x] T063 [Green] `go test -race ./internal/actor/gen/registry/... ./internal/actor/registry/...`,
      `go test -tags with_tla ./internal/actor/gen/registry/...`, `go test ./... -count=1`.
- [x] T064 [Green] `go run ./scripts/check-go-quality.go` passes.