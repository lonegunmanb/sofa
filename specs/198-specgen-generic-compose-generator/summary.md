# Slice 198 - Generic `nib/specgen` Compose Generator

## What changed

- Replaced the merge-only compose backend with a data-driven `ComposeTopology`
  IR in `nib/specgen/gen_compose.go`: resolved participants, typed RPC/outbox
  channels, finite projection, reply domains, ticket/claim pairs, optional
  clock, invariants and properties.
- Added a `ComposePattern` registry for `merge_registry`, `task_registry` and
  `controller_task` with required/allowed edges, participant directions,
  transient-error policy, model sets/bounds, outbox policy, clock policy and
  mandatory cfg obligations. Historical module names still select their
  pattern when `pattern=` is omitted.
- `nib/specgen/compose.go` now parses `pattern=`, `//tla:logical_clock`,
  `//tla:invariant` and `//tla:property`. Compose-function receivers are mapped
  to the declared `//sofa:actor` participants, so validation checks real Actor
  endpoints rather than receiver identifiers such as `ctrl` or `task`.
- QC round 1 repairs:
  - RPC and outbox directions are validated against the selected pattern; a
    reversed ControllerTask edge is rejected.
  - Clock names must be non-colliding TLA+ identifiers and the bound must
    contain the initial value `0` (`name=phase max=-1` is rejected).
  - Custom cfg directives extend, never replace, the pattern's mandatory
    checks; operators absent from the emitted module are rejected.
  - `TaskRegistryCluster` separates the task's local `pending` queue, the
    registry's `reserved` admission and the accepted `lease_pool`. Normal lease
    release, early reservation close and queued cancellation are three distinct
    closure traces.
  - `ControllerTask` records upper-controller durable `adopted` state and
    requires it before ACK. `TaskCreateRecord` enforces the original
    `SubmitDeadline` separately from `reauthorized`, recovery restores lost
    completion notices, and the fixture clock (`MaxTime = 8`) now reaches
    `ResultHorizon = 7`.
  - The merge template binds `merge_outbox`, `registry_outbox`, `MergeResult`
    and `OnWorkerDead` through pattern placeholders and validates each
    transient-error policy, while preserving the original merge bytes.
- QC round 2 repairs:
  - Re-verified QC-001, QC-002 and QC-003 through the real
    `cmd/sofa-spec-gen` CLI. Reversing the ControllerTask outbox, declaring
    `//tla:logical_clock name=phase max=-1`, and adding
    `//tla:property MissingOperator` are each rejected before any artifact is
    written; these findings were stale against the committed round-1 fixes.
  - `TaskRegistryCluster` now records the original ClaimSlot issuance
    (`issued`) and the acknowledged release (`release_acked`). A duplicate
    ClaimSlot replay is reachable after normal release, and
    `ClusterInv_ClosedNeverReopened` / `ClusterInv_ReleaseConsistent` require
    the normal-release tombstone, so omitting it is visible even before the
    replay and a replay that re-leases the claim is rejected.
  - `ControllerTask` keeps unacked receipts through `SubmitDeadline`. Round 3
    refines the `ResultHorizon` behavior: an unadopted result becomes
    `RESULT_UNKNOWN`, while an already adopted upper result is preserved.
- QC round 3 repairs:
  - Re-confirmed QC-001/QC-002 are stale against the committed source: the real
    CLI rejects a reversed ControllerTask outbox and
    `//tla:logical_clock name=phase max=-1`.
  - The module name is validated as a legal TLA+ identifier. Model sets/bounds
    that shadow a template-generated symbol (for example `//tla:bound Init = 1`
    or `//tla:model_set Init = {x}`) are rejected before rendering.
  - Cfg obligations are validated by definition shape, not mere existence.
    Parameterized operators, action formulas with primed lanes, model bounds,
    temporal/liveness formulas requested as invariants, numbers, sets and
    records cannot be emitted in the wrong role.
  - `ControllerTask` now separates the upper controller's knowledge (`status`)
    from the lower lifecycle (`task_state`). Completion retires the live record
    and retains the terminal receipt. Recovery performs the documented
    receipt/`GetTask` lookup, so a retained receipt blocks reauthorization while
    a missing receipt inside the 7-day window makes `ReauthorizeSubmit`
    reachable and the duplicate-execution invariant falsifiable.
  - Receipt expiry preserves an already adopted upper result as `DONE`; only an
    unadopted result transitions to `RESULT_UNKNOWN`.
  - `RegistryReserveClaim(c, w)` records `reserved_worker[c] = w` and
    `TaskAcceptGrant(c, w)` requires that exact grant, so grants to distinct
    workers are distinct lease records and `Cardinality(LeaseOf(c)) <= 1` is not
    true by construction. The protocol guards still prevent a second live lease.
- QC round 4 repairs:
  - `ControllerTask` keeps the verified 16-action `Next` unchanged and adds a
    stated fault model outside it: `ControllerLoseTerminalReceipt` clears a
    completed task's retained receipt inside the 7-day window, and
    `ControllerFaultySpec` can therefore recover as `UNKNOWN`, reauthorize the
    task and execute it twice. The positive `Next` still retains the receipt,
    so `ClusterInv_NoDuplicateExecutionOnReauthorization` is falsifiable on the
    documented lost-receipt trace.
  - `TaskRegistryCluster` replaces the scalar `reserved_worker` lane with
    claim+worker reservation records. `NetworkDuplicateClaim` makes competing
    reservations on distinct workers reachable, while `TaskAcceptGrant`'s
    `LeaseOf(c) = {}` guard remains the only single-live-lease enforcement
    point. `FaultyTaskAcceptGrant` / `ClusterFaultySpec` remove that guard as a
    negative control, so `ClusterInv_UniqueLease` is no longer true by
    construction.
  - Both negative-control specs are absent from the generated `.cfg`; the
    verified `Spec` and its invariants/properties are unchanged.
- QC round 5 repair:
  - `validateClock` now rejects reserved TLA+ keywords, including `IF`, in
    addition to non-identifiers, generated-symbol collisions, module-name
    collisions, model-set/bound collisions and non-positive bounds. The
    ControllerTask fixture fails closed before any TLA/cfg artifact is written.
- Added fixtures and tests in `nib/specgen/gen_compose_test.go` and
  `nib/specgen/gen_compose_template_internal_test.go` covering merge golden
  bytes, resolved IR endpoints, all three TaskRegistry closure traces,
  normal-release replay tombstones, ControllerTask adoption/deadline/recovery/
  horizon/expiry behavior, obligation merging, clock rejection, reversed edges,
  policy drift and per-action lane completeness.

## Verification evidence

- QC-001/002/003 CLI negative proof (all exit non-zero, no TLA/cfg written):
  - reversed ControllerTask outbox -> `actorspec.WireOutbox must be
    {TaskActor, TASK_TO_CONTROLLER, Controller, OnTaskComplete}`.
  - `//tla:logical_clock name=phase max=-1` -> `collides with a generated
    variable or operator`.
  - `//tla:property MissingOperator` -> `is not defined by the emitted module`.
- QC-010/QC-013 CLI negative proof (all exit non-zero before writing artifacts):
  - `//tla:invariant TaskCreateRecord` -> `is parameterized and cannot serve as
    a cfg invariant`.
  - `//tla:invariant MaxTime` -> `is a model bound, not a boolean invariant`.
  - `//tla:invariant Tick` -> `is an action formula, not a state predicate`.
  - `name=bad-name` -> `is not a valid TLA+ module identifier`.
  - `//tla:bound Init = 1` and `//tla:model_set Init = {x}` -> `collides with a
    generated module symbol`.
- QC-015 CLI negative proof (exit non-zero, artifact count `0`):
  - `//tla:logical_clock name=IF max=MaxTime` -> `is a reserved TLA+ keyword`.
- The shipped ControllerTask fixture still renders `VARIABLES Now` and
  `/\ Now < MaxTime`; the merge `.tla`/`.cfg` outputs remain byte-identical.
- Merge zero drift (regenerated and `cmp`-matched against the committed files):
  - `.tla` SHA-256 `5871cfaae7709dc3fb396417f3394c8f6c85be43f1ddd5d732a728e1c3c2f562`
  - `.cfg` SHA-256 `c04ffd1c17ad4dfd0206df6b0ee13bd66bfce67540ef6a76e9b28345393d0a18`
- `go test ./nib/specgen/... -count=1`: passed, including the new
  `TestGenerateCompose_ControllerLostReceiptNegativeControl` and updated
  competing-reservation assertions.
- `go test ./internal/specgen/... ./cmd/sofa-spec-gen/... -count=1`: passed.
- `go test ./... -count=1`: passed through the quality gate.
- `go run ./scripts/check-go-quality.go`: exited 0 after the final round-4
  edits (gofmt, `go vet ./...`,
  `nibboundary ./nib/...`, `golangci-lint` with `funlen <= 80` /
  `gocognit <= 30`, and `go test ./... -count=1`). `golangci-lint` v2.16.0
  reported `0 issues` on each pass and every Go package test was green.
- Formal/chaos compilation: `go test -tags=formal ./internal/specgen/... -c`
  and `go test -tags=chaos ./tests/chaos -c` both succeeded.

## Host-side container validation

`podman`, `docker` and `java` are unavailable in this sandbox, so
`scripts/verify-tla.sh` / containerised `tlc2.TLC` could not run. The existing
`MergeRegistryCluster` model is byte-identical to the committed artifact, and
the new TaskRegistryCluster and ControllerTask modules are rendered and
statically checked (including every action constraining every declared lane).
Host-side TLC verification of the new declarations remains pending for Slice
204.

## Scope discipline

Only `nib/specgen/**`, its testdata, and
`specs/198-specgen-generic-compose-generator/**` were modified.
`internal/legacy/**`, `tools/linters/nibboundary/**` and `tests/chaos/**` were
not modified. No `//nolint` complexity bypass or production test backdoor was
added.
