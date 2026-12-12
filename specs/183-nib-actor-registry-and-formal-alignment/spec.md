# Feature Specification: `nib/actor/registry` Extraction and TLA+ Formal Alignment

**Feature Branch**: `183-nib-actor-registry-and-formal-alignment`

**Created**: 2026-12-12

**Status**: Approved

**Input**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md` (§3, §5, §7),
`docs/stage12/183-nib-actor-registry-and-formal-alignment.md`,
`contracts/actors/registry_spec.go`, `contracts/actors/merge_registry_compose.go`,
`tools/linters/hookspurity/analyzer.go`, `nib/specgen`, `.github/workflows/formal-actor-specs.yml`,
`scripts/check-go-quality.go`, `tools/linters/nibboundary/analyzer.go`.

## Scope

Slice 183 is a pure structural extraction. It moves the `ProcessRegistryActor` substrate out of
`sofa` into the top-level substrate:

- `nib/actor/registry` — the shared protocol DTOs, the placement/anti-starvation scheduler, the
  lifecycle constants, and the legacy hand-written `ProcessRegistryActor`;
- `nib/actor/registry/domain` — the pure decision core (`State`, `Policy`, `Verdict`, and the
  `Register`/`Heartbeat`/`Suspect`/`Claim`/`Release`/`AdjudicateProbe`/`UpdateTaints`/`Sweep`
  transitions);
- `nib/actor/registry/gen/registry` — the model-driven generated actor (`process_registry_actor.gen.go`,
  `domain_iface.gen.go`) plus its hand-written Effects/Logic adapters.

`internal/actor/registry` and `internal/actor/gen/registry` keep compiling through **real type
aliases** and plain function forwards. Slice 191 removes the temporary facades.
`internal/actor/gen/registry/domain` is deleted rather than aliased: after the move it had zero
importers, and the `var Err… = nibdomain.Err…` forward it needs to stay source-compatible is a
package-level mutable variable inside a `domain` package under `internal/actor/`, which is exactly
what `hookspurity` HP003 forbids.

The slice also aligns the model-driven toolchain with the new location: `hookspurity` must recognize
`nib/actor/*/domain`, `sofa-spec-gen` must resolve the generated Go package under `nib/`, generated
Go that lands in `nib/` must import the nib substrate instead of `sofa/internal/...`, and
`.github/workflows/formal-actor-specs.yml` must watch the new paths.

**Forbidden areas (structural, no business change)**: the `ProcessRegistryActor` state machine
(three-state `HEALTHY`/`SUSPECT`/`DEAD`, the 7-dimension placement rejection funnel, taints and
tolerations, `ActiveDrain`, `PendingDeadAcks`, `ProbeNonce` fencing) is moved verbatim and MUST NOT be
edited. `MergeActor` (`internal/actor/gen/merge`) MUST NOT move into `nib/`. This slice does not
modify `web/**`, CLI output, REST/WS JSON, `.sofaplan`, MCP contracts, Dapr state keys, or TLA+
semantics.

## Definitions

- **nib**: the domain-agnostic distributed-DAG substrate at `github.com/lonegunmanb/sofa/nib/...`.
- **Real type alias**: `type X = nibpkg.X`, never `type X nibpkg.X`.
- **Layered generated package**: the generated actor lives in `nib/actor/registry/gen/registry` so its
  directory base name still equals the spec's `package=registry` directive; the DTO package and the
  domain package cannot be merged into it because the generated actor imports the domain and the
  domain imports the DTOs.
- **Substrate imports**: the `actorrt` and `protocol` packages the generator always emits. Generated
  source that lands under `nib/` must import `nib/actorrt` and `nib/protocol`, because NIB001 forbids
  `nib/...` from importing `sofa/internal/...`.

## User Scenarios & Testing

### User Story 1 — The registry substrate is importable without sofa (Priority: P1)

A downstream project can import `nib/actor/registry`, `nib/actor/registry/domain` and
`nib/actor/registry/gen/registry` to run the worker-process registry state machine without importing
any `sofa/internal/...`, `sofa/cmd/...` or `sofa/tools/...` package.

**Acceptance**: `go run ./cmd/nibboundary ./nib/...` reports zero `[NIB001]` findings;
`go build ./nib/actor/registry/...` succeeds.

### User Story 2 — Existing sofa registry call sites remain source-compatible (Priority: P1)

Every existing importer of `internal/actor/registry` and `internal/actor/gen/registry` keeps
compiling and behaving unchanged (`internal/actor/gen/registry/domain` had no remaining importer and
is removed instead of aliased).

**Acceptance**: the internal packages are alias facades with zero behavior; the full
`ProcessRegistryActor` suite, the taint/toleration scheduling suite and the
`MergeActor x ProcessRegistryActor` cluster suite pass unchanged.

### User Story 3 — The model-driven toolchain follows the new location (Priority: P1)

`sofa-spec-gen --verify --check-lock` resolves the generated Go package at its new nib location,
generates byte-identical TLA+ artefacts, and `hookspurity` still enforces HP001–HP005 on the moved
domain package.

**Acceptance**: `go run ./cmd/hookspurity ./nib/actor/...` and `go run ./cmd/hookspurity ./internal/actor/...`
both report zero findings; regression of the registry model from `contracts/actors/registry_spec.go`
matches the committed `verification/tla/generated/ProcessRegistry.{tla,cfg}` byte for byte, so
`proofs.lock.json` needs no refresh.

### User Story 4 — The quality gate stays green (Priority: P1)

**Acceptance**: `go run ./scripts/check-go-quality.go` (gofmt, `go vet ./...`,
`nibboundary ./nib/...`, `go test ./... -count=1 -p 1`) passes.

## Functional Requirements

- **FR-001**: `nib/actor/registry` MUST own the complete shared protocol DTO surface that was declared
  in `internal/actor/registry`: `ProcessRegistryActor` (legacy), `Options`, `ClientStub`,
  `ProcessRecord`, `SlotLease`, `PendingClaim`, `DrainReservation`, `PlacementRejections`,
  `PendingDeadNotice`, `ProbeTargetSnapshot`, `ProbeResultItem`, every request/response DTO,
  `TaintUpdateMode`, `ProcessStatus`, `WorkerLifecycleEvent`, the `Prober`/`DeadNotifier`/
  `ReminderScheduler`/`WorkerEventPublisher` interfaces, and the placement/scheduler helpers.
- **FR-002**: `nib/actor/registry` MUST keep every exported constant, variable and function name and
  its exact value: actor type/ID, default capacities, heartbeat/suspect/probe/dead thresholds,
  reminder name, drain and pending-claim TTLs, dead-record retention, scoring strategy re-exports,
  task kinds, worker lifecycle event kinds/reasons, taint update modes, process statuses, and the
  `UpdateTaints` error sentinels.
- **FR-003**: `nib/actor/registry/domain` MUST own the pure decision core: `State` (+ `NewState`,
  `Clone`, dead-ack helpers), `Policy` (+ `Normalized`), `Verdict` and its constants, `Project`,
  `Reconcile`, `DrainPendingEvents`, `MarkDeadAckPublished`, `RemoveDeadAck`,
  `NormalizeSchedulerAlg`, and the eight transition functions.
- **FR-004**: `nib/actor/registry/gen/registry` MUST own the generated actor, its generated
  `domain_iface.gen.go`, and the hand-written `actor.go`/`effects.go`/`logic.go`/`types.go` adapters,
  keeping the emitted package clause `registry` and every exported symbol unchanged.
- **FR-005**: `nib/actor/registry/domain` MUST stay hookspurity-clean; `tools/linters/hookspurity`
  MUST match `nib/actor/*/domain` in addition to `internal/actor/*/domain`, covered by analyzer
  tests.
- **FR-006**: `nib/specgen` MUST support emitting generated Go whose always-on `actorrt`/`protocol`
  imports point at the nib substrate, selected per generation target, while the default stays the
  current `internal/...` paths so every existing fixture and generated package is byte-identical.
- **FR-007**: `cmd/sofa-spec-gen` MUST resolve the registry generated package under the nib tree
  (scan roots aligned) and MUST select the nib substrate imports when the resolved target lives under
  `nib/`.
- **FR-008**: `contracts/actors/registry_spec.go` and `contracts/actors/merge_registry_compose.go`
  MUST reference the moved DTO package through its nib import path and document the new generated
  file location; the spec directives (`//sofa:actor`, `//tla:*`, `//sofa:rpc`, invariant/liveness
  declarations) MUST be unchanged so the generated TLA+ model stays byte-identical.
- **FR-009**: `internal/actor/registry` and `internal/actor/gen/registry` MUST keep compiling as
  facades built exclusively from real type aliases and plain value/function forwards, each carrying
  the standard Stage 12 deprecation notice. `internal/actor/gen/registry/domain` MUST be removed: it
  had no remaining importer, and the `var` forward a facade would need is an HP003 violation.
- **FR-009b**: The compiler MUST resolve the field shape of an imported request/response struct
  through a Go type alias (`types.Unalias`), so a frozen protocol type reached through a Stage 12
  facade keeps feeding the TLA+ backend; this is behaviour-preserving for every named-type spec and
  is what keeps `TestGenTLA_QualifiedRequestStruct` green on the alias migration.
- **FR-010**: `.github/workflows/formal-actor-specs.yml` MUST watch the new nib paths and run the
  domain purity gate over both trees.
- **FR-011**: No file under the parallel-owner forbidden areas may be modified:
  `internal/session/**`, `nib/session/**`, `internal/worker/daemon/**`,
  `nib/worker/executor/**`, `web/**`, `internal/actor/gen/merge/**` business logic,
  `verification/tla/generated/proofs.lock.json`.

## Non-Functional Requirements

- **NFR-001**: Zero behavior change: identical Dapr state keys/JSON, identical placement scoring,
  identical rejection counters, identical lifecycle event payloads, identical error strings.
- **NFR-002**: Zero TLA+ drift: regenerating `ProcessRegistry.{tla,cfg}` and
  `MergeRegistryCluster.{tla,cfg}` from the retargeted specs reproduces the committed artefacts byte
  for byte, so `proofs.lock.json` needs no refresh.
- **NFR-003**: `go test ./nib/... ./internal/actor/... -count=1 -p 1` passes.
- **NFR-004**: `gofmt`, `go vet ./...`, `nibboundary ./nib/...`, `go run ./cmd/hookspurity ./...` and
  `go run ./scripts/check-go-quality.go` pass.

## Key Entities

- `nib/actor/registry.ProcessRecord` / `SlotLease` / `PendingClaim` / `DrainReservation` — persisted
  worker registry records.
- `nib/actor/registry.PlacementRejections` — the 7-dimension placement funnel counter.
- `nib/actor/registry/domain.State` / `Policy` / `Verdict` — pure decision core.
- `nib/actor/registry/gen/registry.ProcessRegistryActor` / `RegistryCtrl` / `RegistryDomain` — the
  generated Dapr actor and its control-state projection.
- `internal/actor/registry`, `internal/actor/gen/registry` — transitional facades.

## Success Criteria

- SC-001: The moved suites pass unchanged from their new nib location.
- SC-002: `nib/...` imports no sofa `internal/`, `cmd/`, or `tools/` package.
- SC-003: `hookspurity` and `nibboundary` report zero findings, and the committed TLA+ artefacts need
  no refresh.
- SC-004: The full repository quality command passes before completion.
- SC-005: No forbidden-area file or `web/**` file changes.
