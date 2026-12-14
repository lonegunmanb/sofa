# Feature Specification - Slice 198: generic `nib/specgen` compose generator

## Summary

Stage 13 phase B upgrades the cross-actor compose backend of `nib/specgen` from a
single hard-coded `MergeActor` x `ProcessRegistryActor` skeleton into a
data-driven composition generator. The generator must continue to render the
existing `MergeRegistryCluster` model byte-for-byte, while gaining first-class
support for the two Stage D compositions:

- `TaskRegistryCluster`: `TaskActor` x `ProcessRegistryActor`, deterministic
  (clock-free) `ClosedClaims` model with the four required safety/liveness
  properties.
- `ControllerTask`: upper Controller x `TaskActor`, discrete logical clock and
  exactly 16 submit/complete/lose-notice/ack/reclaim actions.

This slice changes only the generator, its compose-declaration IR and its
tests. It writes no `TaskActor` business code and no `contracts/actors/*.go`
file (Slice 204 owns the real declarations).

## Goals

- Introduce a generic compose topology IR carrying participants, message
  channels, an optional logical clock, and configurable invariants/properties.
- Resolve the composition pattern from an explicit `pattern=` attribute or, for
  backwards compatibility, the module name.
- Keep `MergeRegistryCluster.tla` and `.cfg` byte-identical to the committed
  artifacts and keep `scripts/verify-tla.sh` green.
- Render a valid, finite `TaskRegistryCluster` module and `.cfg` from a
  `task_registry` declaration.
- Render a valid, finite `ControllerTask` module and `.cfg` from a
  `controller_task` declaration with an optional `//tla:logical_clock`.
- Fail closed on unsupported patterns, missing/extra wiring, missing model
  sets/bounds, and clock misuse.

## Non-Goals

- No `TaskActor`, `ProcessRegistryActor` protocol implementation change
  (Slices 202-203).
- No real `contracts/actors/task_registry_compose.go` or
  `controller_task_compose.go` declaration (Slice 204).
- No TLC execution of the new models in this slice; containerised verification
  of the new declarations belongs to Slice 204.
- No edits under `internal/legacy/**`, `tools/linters/nibboundary/**`, or
  `tests/chaos/**`.
- No `//nolint` complexity bypass and no production test backdoor.

## User Stories

### US1 - Data-driven compose declarations

As a formal-verification author, I can describe a two-actor composition with
`//sofa:compose name=... pattern=...`, `//tla:model_set`, `//tla:bound`,
`//tla:wire_reply`, typed `actorspec.WireRPC` / `actorspec.WireOutbox` calls,
an optional `//tla:logical_clock`, and optional `//tla:invariant` /
`//tla:property` directives, without editing generator code.

Acceptance:
- A declaration without `pattern=` infers the pattern from
  `MergeRegistryCluster`, `TaskRegistryCluster` or `ControllerTask`.
- An unknown pattern or an unknown module name fails closed with a message that
  names the supported patterns.
- RPC receivers are resolved to the declared `//sofa:actor` participants, and
  every RPC/outbox direction is validated against the selected pattern.

### US2 - Zero-drift `MergeRegistryCluster`

As a maintainer, I can regenerate the existing cluster model and observe no
byte change.

Acceptance:
- `GenerateCompose` on `contracts/actors/merge_registry_compose.go` produces
  exactly the committed `verification/tla/generated/MergeRegistryCluster.tla`
  and `.cfg` bytes.
- All existing `internal/specgen` compose tests, including the action/variable
  completeness and negative controls, stay green.
- `scripts/verify-tla.sh` stays green (or its container-execution limitation is
  recorded while regeneration and lock comparison pass).

### US3 - `TaskRegistryCluster` skeleton

As a Stage D verifier, I can render a deterministic clock-free model that checks:

1. at most one valid lease per `ClaimKey`;
2. a closed `ClaimKey` never obtains a lease again;
3. ordinary lease release, early close of a registry reservation and
   cancellation before any reservation are three distinct traces, all leaving
   the claim closed, out of every queue/reservation set and unleased;
4. a cancelled claim eventually holds zero leases;
5. a late duplicate `ClaimSlot` replay after a normal release is rejected by
   the release tombstone, so a missing normal-release tombstone is observable
   in both the closure and no-reacquisition invariants;
6. competing reservations for one claim on distinct workers are reachable
   through a duplicate `ClaimSlot` retry, so `ClusterInv_UniqueLease` is
   enforced by the grant-time `LeaseOf(c) = {}` guard rather than being true by
   construction. `ClusterFaultySpec` exposes the matching guard-removal
   negative control.

Acceptance:
- The generated module defines
  `ClusterInv_UniqueLease`, `ClusterInv_ClosedNeverReopened`,
  `ClusterInv_ReleaseConsistent` and
  `ClusterLive_NoLeaseAfterCancel`.
- The generated `.cfg` lists exactly those invariants/properties.
- The task's local queue and the registry's admitted reservation are separate
  states, so an early close can never precede `ClaimSlot`.
- A reservation carries its claim and worker, and `NetworkDuplicateClaim` can
  produce two competing reservations; `TaskAcceptGrant` is the single-live-
  lease enforcement point. The generated module also defines
  `FaultyTaskAcceptGrant`, `ClusterFaultyNext` and `ClusterFaultySpec`, which
  are absent from the verified `Next`/`Spec` and witness the non-vacuous
  failure.
- No logical clock variable is emitted.

### US4 - `ControllerTask` skeleton

As a Stage D verifier, I can render a clocked upper/lower composition with 16
actions including `TaskCompleteTask`, `TaskLoseCompletionNotice`,
`ControllerAckTerminal` and `ControllerCollectAckedTerminal`, and the safety
invariants `ClusterInv_NoResurrectionAfterCancel` and
`ClusterInv_NoDuplicateExecutionOnReauthorization`.

Acceptance:
- The logical clock advances discretely (`now' = now + 1`) up to a declared
  bound.
- The controller's durable adoption is modelled separately from lower-task
  completion and is a prerequisite of `ControllerAckTerminal`.
- A delayed original submission cannot create or execute after
  `SubmitDeadline`; only `ControllerReauthorizeSubmit` restarts admission.
- The terminal receipt is retained until an explicit ack/GC action, and
  re-authorisation is blocked while it exists. The fixture clock reaches
  `ResultHorizon`, so the unacked live-record expiry path is reachable; that
  GC action is what retires an unacked receipt.
- The verified `Next` never drops a completed task's terminal receipt. The
  module also defines `ControllerLoseTerminalReceipt` and
  `ControllerFaultySpec`; that stated fault model can clear the receipt inside
  the 7-day window, recover as `UNKNOWN`, reauthorize the completed task and
  violate `ClusterInv_NoDuplicateExecutionOnReauthorization`, so the retention
  guard is falsifiable rather than vacuous.
- Unacknowledged receipts survive `SubmitDeadline`. At `ResultHorizon` the
  retained receipt and pending notice expire; an already adopted upper result
  remains known and `DONE`, while an unadopted result becomes `RESULT_UNKNOWN`.
  Post-expiry delivery and ACK stay blocked, and reauthorization is only
  reachable when the receipt lookup is `NOT_FOUND` inside the 7-day horizon.
- The generated `.cfg` lists `TypeOK` plus the two safety invariants.

## Functional Requirements

- FR-001: `nib/specgen` exposes a `ComposeTopology` IR with participants,
  channels, optional clock, invariants and properties.
- FR-002: Supported patterns are `merge_registry`, `task_registry` and
  `controller_task`; `pattern=` is optional and falls back to the module name.
- FR-003: `//tla:logical_clock name=<var> max=<bound-or-int>` is parsed and
  validated; the name must be a non-colliding TLA+ identifier that is not a
  reserved TLA+ keyword, and the bound must contain the initial value `0`.
  Patterns that do not model a clock reject it, and `controller_task` requires
  it.
- FR-004: `//tla:invariant <Name>` and `//tla:property <Name>` extend, never
  replace, the selected pattern's mandatory `.cfg` obligations. Names that the
  emitted module does not define are rejected.
- FR-005: Existing merge drift diagnostics keep their exact wording.
- FR-006: Merge output is byte-identical to the committed artifacts.
- FR-007: `task_registry` requires `Workers` and `Claims` model sets and the
  `ClaimSlot`/`ReleaseSlot` RPC edges with their declared reply domains.
  It also models a late duplicate `ClaimSlot` after normal release and makes
  the release tombstone a precondition of both closure and no-reacquisition.
  Reservations are per-worker records, duplicate delivery can create competing
  reservations, and the grant-time `LeaseOf(c) = {}` guard enforces the
  unique-lease invariant with a guard-removal negative control.
- FR-008: `controller_task` requires a `Tasks` model set, `MaxTime`,
  `MaxExecutions`, `SubmitDeadline` and `ResultHorizon` bounds, a logical clock,
  the `SubmitTask`/`AckTerminal` RPC edges, and one `TASK_TO_CONTROLLER` /
  `OnTaskComplete` outbox in the `TaskActor -> Controller` direction. Its
  16-action model expires unacked receipts at `ResultHorizon`, records
  `RESULT_UNKNOWN`, and blocks post-expiry delivery and ACK. A separate,
  non-verified receipt-loss fault model makes the duplicate-execution invariant
  falsifiable on the documented lost-receipt trace.
- FR-009: Generated modules contain no unsubstituted `%PLACEHOLDER%` token and
  are byte-stable across runs.
- FR-010: Merge actor-specific lanes, result/notice operators and transient
  policies are pattern data; the template and validator must not accept a
  declaration whose policy drifts from the frozen merge model.

## Success Criteria

- `go test ./nib/specgen/... -count=1` passes with the new golden/IR/clock
  tests.
- `go test ./... -count=1` passes, including the existing `internal/specgen`
  compose tests.
- `go run ./cmd/nibboundary ./nib/...` is clean.
- `go run ./scripts/check-go-quality.go` passes, including gofmt, `go vet`,
  `golangci-lint` (`funlen <= 80`, `gocognit <= 30`) and `go test`.
- Regenerating `MergeRegistryCluster` with `cmd/sofa-spec-gen` matches the
  committed artifacts byte-for-byte.
- No forbidden/parallel-owned path is modified.
