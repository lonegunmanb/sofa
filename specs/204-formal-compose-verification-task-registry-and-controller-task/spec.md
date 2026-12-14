# Feature Specification - Slice 204: Cross-Actor Formal Composition and Negative Controls

## Summary

Stage 13 phase D adds the two cross-actor formal verification models backed by
the Slice 198 generic compose generator:

1. `TaskRegistryCluster` (`contracts/actors/task_registry_compose.go`), a
   clock-free `TaskActor` x `ProcessRegistryActor` model proving the
   `ClosedClaims` protocol across normal release, queued reservation close,
   unreached close, cancellation, duplicate delivery and retried claims.
2. `ControllerTask` (`contracts/actors/controller_task_compose.go`), a clocked
   upper-controller x lower-`TaskActor` model with 16 actions proving
   cancellation is sticky and a retained `TerminalReceipt` prevents duplicate
   execution after crash, lost notice and reauthorization.

Both models are generated only by `sofa-spec-gen`, exhaustively checked with the
containerized pinned `tlc2.TLC`, and locked in
`verification/tla/generated/proofs.lock.json`. Two formal negative controls
demonstrate the invariants are not vacuous.

## Goals

- Declare `TaskRegistryCluster` with `Workers={w1,w2}` and `Claims={c1,c2}` and
  the `ClaimSlot`/`ReleaseSlot` edges in the `task_registry` pattern.
- Declare `ControllerTask` with `Tasks={t1,t2}`, `MaxTime=8`,
  `MaxExecutions=2`, `SubmitDeadline=2`, `ResultHorizon=7`, logical clock
  `Now`, the `SubmitTask`/`AckTerminal` edges and the `TASK_TO_CONTROLLER`
  outbox.
- Keep `Controller` as an explicit upper-layer participant anchor: it is
  compose-only and never becomes a standalone single-actor TLA+ model or Go
  package.
- Generate `TaskRegistryCluster.{tla,cfg}` and `ControllerTask.{tla,cfg}` and
  stamp both into `proofs.lock.json` from a real TLC run; never hand-edit the
  lock hashes.
- Add `verification/tla/negative_control_stage13_test.go` (`//go:build formal`)
  with two controlled counterexamples:
  - removing the normal-release `ClosedClaims` write lets a late `ClaimSlot`
    replay reacquire a lease and violates `ClusterInv_ClosedNeverReopened`;
  - dropping a completed task's `TerminalReceipt` lets recovery reauthorize and
    execute it twice, violating
    `ClusterInv_NoDuplicateExecutionOnReauthorization`.
- Register `TaskActor`, `ClaimLifecycleGC`, `TaskRegistryCluster` and
  `ControllerTask` in `.github/workflows/formal-actor-specs.yml`.

## Non-Goals

- No changes to `nib/specgen` generator behavior or templates (Slice 198 is the
  frozen generator).
- No production `Controller` actor, server, client, worker or CLI code.
- No changes to `.golangci.yml`, quality-gate scripts or `hookspurity`.
- No manual edits to generated `.tla`/`.cfg` files or `proofs.lock.json`.

## User Stories

### US1 - Task and registry close semantics agree under replay

As a scheduler verifier, I can exhaustively check that a claim key has at most
one live lease, a closed key never reopens, all three close paths agree, and
cancelled claims converge to zero leases even with duplicate and replayed
`ClaimSlot` requests.

Acceptance:
- `TaskRegistryCluster.tla` defines `ClusterInv_UniqueLease`,
  `ClusterInv_ClosedNeverReopened`, `ClusterInv_ReleaseConsistent` and
  `ClusterLive_NoLeaseAfterCancel`.
- `TaskRegistryCluster.cfg` lists those obligations under the verified `Spec`.
- The generated model contains the three close actions
  (`RegistryCloseFreed`, `RegistryCloseReservation`, `RegistryCloseUnreached`)
  and the replay/duplicate network actions.
- No logical clock is emitted for this deterministic model.

### US2 - A terminal receipt blocks double execution

As a control-plane verifier, I can exhaustively check that cancellation never
resurrects a task and that a completed task executes at most once even when its
completion notice is lost, the controller crashes and a reauthorization is
attempted inside the 7-day horizon.

Acceptance:
- `ControllerTask.tla` advances the discrete logical clock and has exactly 16
  actions in `Next`.
- `ControllerTask.cfg` lists `TypeOK`, `ClusterInv_NoResurrectionAfterCancel`
  and `ClusterInv_NoDuplicateExecutionOnReauthorization`.
- `ControllerReauthorizeSubmit` is reachable only after the receipt lookup
  reports `UNKNOWN` inside `ResultHorizon`; receipt retention is what blocks it
  after completion.
- The generated module retains the stated fault model
  (`ControllerLoseTerminalReceipt` / `ControllerFaultySpec`) outside the
  verified `Next`.

### US3 - Formal defects are caught by controlled negative controls

As a maintainer, I can run the `//go:build formal` negative-control tests and
observe TLC refute the exact invariant for each protocol defect.

Acceptance:
- The `ClosedClaims` normal-release omission mutant is refuted with
  `Invariant ClusterInv_ClosedNeverReopened is violated` and a counterexample
  containing the late replay path.
- The lost-`TerminalReceipt` fault run (`ControllerFaultySpec`) is refuted with
  `Invariant ClusterInv_NoDuplicateExecutionOnReauthorization is violated` and a
  counterexample containing receipt loss, reauthorization and a second
  execution.
- `go test -tags=formal -c ./verification/tla/...` compiles cleanly.

## Functional Requirements

- FR-001: `contracts/actors/task_registry_compose.go` declares the
  `TaskRegistryCluster` cluster with the exact `task_spec.go` and
  `registry_spec.go` participants and typed `ClaimSlot`/`ReleaseSlot` edges.
- FR-002: `contracts/actors/controller_task_compose.go` declares the
  `ControllerTask` cluster with the exact clock, bounds, model set, RPC edges
  and consuming outbox required by the `controller_task` pattern.
- FR-003: The upper `Controller` participant is represented by a compose-only
  participant anchor with a `//sofa:actor` directive, no standalone model, and
  no generated Go package.
- FR-004: All TLA+ and `.cfg` artifacts are produced by `sofa-spec-gen`; the
  ledger is refreshed only by `--verify --update-lock` after real TLC passes.
- FR-005: `verification/tla/negative_control_stage13_test.go` is guarded by
  `//go:build formal`, skips only when the pinned jar or container runtime is
  unavailable, and asserts the exact violated invariant for both controls.
- FR-006: `.github/workflows/formal-actor-specs.yml` passes `claim_gc_spec.go`,
  `merge_claim_timing_spec.go`, `task_spec.go`, `task_registry_compose.go` and
  `controller_task_compose.go` to the verification gate so `--check-lock` sees
  the complete 9-model ledger without stale-record drift, and runs the Stage 13
  formal negative controls.

## Success Criteria

- `scripts/verify-tla.sh` verifies every generated model and reports zero drift
  against `proofs.lock.json`.
- `TaskRegistryCluster` and `ControllerTask` have locked SHA-256 fingerprints
  and positive distinct-state counts.
- Both Stage 13 negative-control tests detect their expected violations.
- `go test -tags=formal -c ./verification/tla/...` compiles.
- `go run ./scripts/check-go-quality.go` passes, including `golangci-lint`
  (`funlen <= 80`, `gocognit <= 30`), `nibboundary ./nib/...` and `go test`.

## Scope Discipline

Writable scope is limited to `contracts/actors/`, `verification/tla/`,
`.github/workflows/formal-actor-specs.yml`, and this slice's specification
directory. No parallel sibling or forbidden path is modified.
