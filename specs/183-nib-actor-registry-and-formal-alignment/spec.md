# Feature Specification: `nib/actor/registry` Extraction and TLA+ Alignment

**Feature Branch**: `183-nib-actor-registry-and-formal-alignment`

**Created**: 2026-12-12

**Status**: Approved

**Input**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md` (§3, §5),
`docs/stage12/183-nib-actor-registry-and-formal-alignment.md`,
`tools/linters/hookspurity/analyzer.go`, `nib/specgen/gen_go.go`, `cmd/sofa-spec-gen/main.go`,
`.github/workflows/formal-actor-specs.yml`.

## Scope

Slice 183 is a pure structural extraction. It moves the domain-neutral `ProcessRegistryActor`
substrate out of sofa's `internal/` tree into the top-level `nib` module:

- `nib/actor/registry`: the shared worker/lease/slot DTOs (`ProcessRecord`, `ClaimSlotReq`,
  `ClaimSlotResp`, `PlacementRejections`, taints, device groups, dead records), the capacity
  arithmetic, the multi-dimensional scheduler, and the legacy hand-written actor surface;
- `nib/actor/registry/domain`: the pure, I/O-free reducer (`state.go`, `logic.go`, `events.go`,
  `scheduler.go`) that `hookspurity` and `specgen` scan as `*actor*/domain`;
- `nib/actor/gen/registry`: the model-driven generated `ProcessRegistryActor`
  (`process_registry_actor.gen.go`, `domain_iface.gen.go`, `effects.go`, `logic.go`) plus its
  regression suites.

The former `internal/actor/registry` and `internal/actor/gen/registry` packages remain as
transitional facades built exclusively from real Go type aliases, constant re-exports, and thin
forwarding functions. Slice 191 deletes them.

Tooling is aligned with the new on-disk layout: `contracts/actors` resolves the registry spec to the
`nib` package, `nib/specgen` gains module-import overrides so generated code imports `nib/...` instead
of `internal/...`, `cmd/sofa-spec-gen` discovers actors under both `internal/actor` and `nib/actor`,
`tools/linters/hookspurity` gates `nib/actor/*/domain` exactly like `internal/actor/*/domain`, and
`.github/workflows/formal-actor-specs.yml` triggers on and verifies the `nib` paths.

This slice does not modify `web/**`, `MergeActor` business semantics or its location, any
`ProcessRegistryActor` state-machine rule, Dapr State wire names, CLI output, REST/WS JSON,
`.sofaplan`, MCP contracts, or the TLA+ contract.

## Definitions

- **nib**: the domain-agnostic distributed-DAG substrate at `github.com/lonegunmanb/sofa/nib/...`.
- **Real type alias**: `type X = nibpkg.X`, never `type X nibpkg.X`.
- **Transitional facade**: a package whose entire body is aliases/re-exports/forwards to `nib`.
- **Generated ledger**: the `GoFiles` list in `formal_tlc_test.go` that feeds the TLA+ differential
  model selection.

## User Scenarios & Testing

### User Story 1 — Registry substrate usable without sofa internals (Priority: P1)

An external consumer (such as `r42`) can import the cluster registry actor, its shared DTOs, and its
pure domain reducer without pulling any `sofa/internal`, `sofa/cmd`, or `sofa/tools` code.

**Acceptance**: `go list -deps ./nib/actor/...` contains no `github.com/lonegunmanb/sofa/internal`,
`.../cmd`, or `.../tools` package; `go run ./cmd/nibboundary ./nib/...` reports zero `[NIB001]`
findings; `nib/actor/registry/domain` imports only `nib/sched`, `nib/spec`, `nib/sandbox/spec`,
`nib/devicehealth`, `uuid` and the standard library.

### User Story 2 — Existing sofa call sites remain source-compatible (Priority: P1)

Every existing package that imports `internal/actor/registry` or `internal/actor/gen/registry` keeps
compiling and behaving unchanged, including `MergeActor` and its M2b cluster integration tests.

**Acceptance**: `internal/actor/registry/registry_alias.go` and
`internal/actor/gen/registry/registry_alias.go` contain only real aliases, constant/variable
re-exports, and forwarding functions; `go build ./...` and the existing `internal/actor/merge`,
`internal/actor/node`, `internal/actor/run`, `server` suites pass with no call-site rewrite.

### User Story 3 — Codegen and formal verification follow the move (Priority: P1)

The model-driven pipeline regenerates the actor into `nib/actor/gen/registry`, and the TLA+ artefacts
and proofs lock stay byte-identical.

**Acceptance**: `go run ./cmd/sofa-spec-gen` reports no drift for the committed generated files;
regenerating `verification/tla/generated/*` produces MD5-identical files; `--verify --check-lock`
reports "check-lock: 4 model(s) match proofs.lock.json".

### User Story 4 — Hook purity gate covers the extracted domain (Priority: P1)

`hookspurity` enforces the same purity contract on `nib/actor/*/domain` as on
`internal/actor/*/domain`, and rejects the `nib` runtime escape hatches.

**Acceptance**: `go run ./cmd/hookspurity ./...` exits 0; the analyzer's target matcher accepts
`sofa/internal/actor/bad/domain` and `sofa/nib/actor/bad/domain` fixtures; `nib/actorrt`,
`nib/daprhost`, and `nib/actor/relay` are forbidden imports for a domain package.

## Functional Requirements

- **FR-001**: `nib/actor/registry` MUST own the shared registry DTOs, the scheduling algorithms, and
  the legacy hand-written actor surface previously in `internal/actor/registry`.
- **FR-002**: `nib/actor/registry/domain` MUST own the pure reducer, event constructors, and
  scheduler projection previously in `internal/actor/gen/registry/domain`, and MUST NOT import
  `sofa/internal/...`, `sofa/cmd/...`, `sofa/tools/...`, Dapr, `os`, `net`, or `sync`.
- **FR-003**: `nib/actor/gen/registry` MUST own the generated `ProcessRegistryActor` artefacts and
  their regression suites; the generated import block MUST reference `nib/actorrt`,
  `nib/protocol`, `nib/actor/registry`, and `nib/actor/registry/domain`.
- **FR-004**: The generated actor directory name MUST equal the spec package name (`registry`) so
  `resolveActorGoPackage` resolves it unambiguously; therefore `nib/actor/gen/registry`, not
  `nib/actor/registry/gen`.
- **FR-005**: `internal/actor/registry` and `internal/actor/gen/registry` MUST be transitional
  facades of real type aliases (`type X = nibpkg.X`), constant/var re-exports, and forward
  functions; no `type X nibpkg.X` definitions are permitted.
- **FR-006**: `nib/specgen` MUST accept per-module import overrides (`GoGenOptions.ModuleImports`) so
  generated code can target `nib/` module paths without forking the template.
- **FR-007**: `cmd/sofa-spec-gen` MUST discover actor packages under `nib/actor` and
  `nib/actor/gen` in addition to `internal/actor` and `internal/actor/gen`, re-run generation with
  the nib module imports after resolution, and stay byte-idempotent.
- **FR-008**: `contracts/actors` MUST reference the `nib` registry package for its type-level binding
  anchors (`registry_spec.go`, `merge_registry_compose.go`); `merge_spec.go` and
  `publication_spec.go` remain bound to `internal/actor/merge` because `MergeActor` is out of scope.
- **FR-009**: `tools/linters/hookspurity` MUST treat any package path whose name is `domain` and
  which lives under `/internal/actor/` or `/nib/actor/` as a target, and MUST forbid
  `nib/actorrt`, `nib/daprhost`, and `nib/actor/relay` imports there.
- **FR-010**: `.github/workflows/formal-actor-specs.yml` MUST trigger on the `nib` paths and run
  `go run ./cmd/hookspurity ./internal/actor/... ./nib/actor/...`.
- **FR-011**: `internal/actor/gen/registry/formal_tlc_test.go` MUST stay under `internal/` (it needs
  `internal/specgen` and `internal/tlcrunner`) while its generated-file ledger points at
  `nib/actor/gen/registry/*.gen.go`.
- **FR-012**: `verification/tla/generated/proofs.lock.json` and every generated TLA+/CFG file MUST
  remain byte-identical; no `--update-lock` run is permitted in this slice.
- **FR-014**: `nib/specgen` MUST resolve a package-qualified request/response struct through a
  transitional type alias, so a `//sofa:rpc` binding that names `internal/...` aliases keeps
  generating the same TLA+ actions as the moved `nib` types.
- **FR-015**: No file under the parallel-owner forbidden areas may be modified:
  `internal/session/**`, `nib/session/**`, `internal/worker/daemon/**`,
  `nib/worker/executor/**`, and `web/**`.

## Non-Functional Requirements

- **NFR-001**: Zero behavior change for the registry state machine (`HEALTHY`/`SUSPECT`/`DEAD`), the
  seven-dimension placement rejection funnel, taints/tolerations, `ActiveDrain`,
  `PendingDeadAcks`, `ProbeNonce` fencing, and every Dapr State JSON key.
- **NFR-002**: `go test ./nib/actor/... ./internal/actor/... ./cmd/sofa-spec-gen ./nib/specgen
  ./tools/linters/hookspurity` passes with `-count=1`.
- **NFR-003**: `gofmt`, `go vet ./...`, `nibboundary ./nib/...`, `hookspurity ./...`, and
  `go run ./scripts/check-go-quality.go` all pass.

## Key Entities

- `nib/actor/registry.ProcessRecord` / `ClaimSlotReq` / `ClaimSlotResp` — shared lease DTOs.
- `nib/actor/registry.PlacementRejections` — the seven-dimension rejection funnel.
- `nib/actor/registry.Scheduler` — bin-pack/spread multi-dimensional placement.
- `nib/actor/registry/domain.State` / `Eval` — pure reducer used by the generated actor.
- `nib/actor/gen/registry.ProcessRegistryActor` — model-driven Dapr Actor implementation.
- `internal/actor/{registry,gen/registry}` — transitional alias facades (removed by slice 191).

## Success Criteria

- SC-001: Every existing registry, scheduling, taint/toleration, and `MergeActor x
  ProcessRegistryActor` composition test passes unchanged.
- SC-002: `nib/...` imports no sofa `internal/`, `cmd/`, or `tools/` package.
- SC-003: Regenerated Go and TLA+ artefacts are byte-identical; `proofs.lock.json` is untouched.
- SC-004: The full repository quality command passes before completion.
- SC-005: No forbidden-area file or `web/**` file changes.
