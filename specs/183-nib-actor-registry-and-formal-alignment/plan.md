# Implementation Plan: Slice 183 — `nib/actor/registry` and Formal Alignment

**Feature Branch**: `183-nib-actor-registry-and-formal-alignment`

**Created**: 2026-12-12

**Status**: Implemented

## Constitution Check

- **I. Spec-First Delivery**: `spec.md`, this plan, and `tasks.md` exist before closure; every task is
  checked with verification evidence in `/.sofa/artifacts/summary.md`. PASS.
- **II. TDD**: The moved `ProcessRegistryActor` suites (base DTO/legacy actor, placement scheduler,
  generated actor, issue-49 regression) are the behavioral safety net and are moved with the code and
  updated to the nib import paths; new tests pin the hookspurity `nib/actor/*/domain` scope and the
  specgen nib substrate import selection. PASS.
- **III. Pure Core & Real-Dependency Boundaries**: the pure decision core stays I/O-free in
  `nib/actor/registry/domain`; Dapr state/reminder/relay coupling stays in the generated and legacy
  actor files. PASS.
- **IV. Runtime Enforcement Over Prompt Trust**: the taint/toleration placement funnel,
  `ActiveDrain` reservation, `PendingDeadAcks` outbox and `ProbeNonce` fencing are moved verbatim; no
  prompt or model decides placement. PASS.
- **V. Single-Node & Distributed Parity**: the same actor and the same Dapr state keys are used by
  `--dev`, standalone worker and distributed deployments. PASS.
- **VI. Research-First & Surgical Sizing**: one slice covers one actor substrate plus the toolchain
  alignment it strictly requires; the parallel-owner packages are untouched. PASS.

## Technical Context

- Go module: `github.com/lonegunmanb/sofa`.
- New packages: `nib/actor/registry`, `nib/actor/registry/domain`, `nib/actor/registry/gen/registry`.
- Transitional facades: `internal/actor/registry`, `internal/actor/gen/registry`.
  `internal/actor/gen/registry/domain` is deleted instead of aliased: zero importers remain, and the
  `var Err… = nibdomain.Err…` forward it needs is an HP003 package-level mutable variable inside a
  `domain` package under `internal/actor/`.
- Moved test suites: `registry_test.go`, `scheduler_test.go`, `attributes_internal_test.go` (base),
  `registry_test.go`, `scheduler_test.go`, `issue49_regression_test.go` (generated).
- Test that stays: `internal/actor/gen/registry/formal_tlc_test.go` (`//go:build formal`), because it
  imports `internal/specgen` and `internal/tlcrunner`, which a nib package may not import.
- Gates: `go run ./cmd/hookspurity ./...`, `go run ./cmd/nibboundary ./nib/...`,
  `go run ./cmd/sofa-spec-gen --verify --check-lock`, `go run ./scripts/check-go-quality.go`.

## Design Decisions

1. **Layering instead of a single package.** `nib/actor/registry` (DTOs) cannot host the generated
   actor: the generated actor imports the domain, the domain imports the DTOs, and both the DTO and
   generated packages declare `ActorType`/`GlobalActorID`. The blueprint permits "合并或清晰分层", so
   the extracted tree is `nib/actor/registry` → `nib/actor/registry/domain` →
   `nib/actor/registry/gen/registry`. The generated directory base name stays `registry`, so the
   spec's `package=registry` directive and the `<snake>_actor.gen.go` anchor still resolve.
2. **Imports are rewritten to nib leaves.** Every dependency of the moved packages was already a nib
   facade, so the rewrite is mechanical: `nib/actor/relay`, `nib/actorrt`, `nib/daprhost`,
   `nib/devicehealth`, `nib/protocol`, `nib/sandbox/spec`, `nib/sched`, `nib/spec`. The existing
   local qualifiers (`regtypes`, `registrydomain`, `sandboxspec`, `corespec`, `wontonsched`,
   `genregistry`) are preserved so the moved bodies stay byte-identical apart from import paths.
3. **Facades contain zero logic.** Each internal package becomes one alias file with real type
   aliases (`type X = nib.X`), constant forwards, variable forwards for the `UpdateTaints` error
   sentinels, and one-line function forwards — matching the style already used by
   `internal/actorrt/actorrt_alias.go`.
4. **The generator selects substrate imports per target.** `nib/specgen.GoGenOptions` gains
   `SubstrateImports`, an override for the always-on `actorrt`/`protocol` module imports. The default
   remains the current `internal/...` paths, so `merge` and `publication` generated files stay
   byte-identical; `cmd/sofa-spec-gen` selects the nib map only when the resolved target lives under
   `nib/`. This keeps the nib boundary enforceable without touching other actors' generated code.
5. **Target resolution learns the nib scan root.** `scanGeneratedPackages` keeps scanning
   `internal/actor` and `internal/actor/gen` and additionally scans `nib/actor/registry/gen`, so the
   registry actor resolves to exactly one candidate at its new location.
6. **hookspurity matches both trees.** `isTargetDomainPkg` accepts `/nib/actor/` as well as
   `/internal/actor/`, so HP001–HP005 keep guarding the moved pure core; the analyzer tests gain an
   explicit nib fixture case and a non-actor nib package negative case.
7. **The TLA+ model is the drift oracle.** The spec directives are unchanged, so the frozen
   extractor must reproduce the committed `ProcessRegistry.{tla,cfg}` and
   `MergeRegistryCluster.{tla,cfg}` byte for byte. Any difference is a defect in this slice, not a
   reason to refresh `proofs.lock.json`.

## Blast Radius & Verification

- High blast radius: `internal/actor/registry` has ~50 importers (`merge`, `gen/merge`, `node`, `run`,
  `server`, `cli`, `mcpserver`, integration suites), and `internal/actor/gen/registry` is hard-wired
  into `cli/server_cmd.go` and the server/run/worker-daemon integration suites. Package identity is
  preserved by aliases, so no call site changes.
- Safety net ordering: `go build ./...` → targeted `go test` of the moved packages and their
  importers → TLA+ regression (byte compare) → `hookspurity ./...` → `nibboundary ./nib/...` →
  `go run ./scripts/check-go-quality.go`.
- Structural tooling: `go list -deps` to prove no nib package reaches `sofa/internal|cmd|tools`,
  `gofmt -l` for formatting, `go vet ./...` for the facade surface.

## Forbidden Areas

No changes to `internal/session/**`, `nib/session/**`, `internal/worker/daemon/**`,
`nib/worker/executor/**`, `web/**`, `verification/tla/generated/**`, `proofs.lock.json`,
`MergeActor` business semantics, or any `ProcessRegistryActor` state-machine logic.

## Verification Commands

```bash
go build ./...
go test ./nib/actor/registry/... ./internal/actor/registry ./internal/actor/gen/registry/... ./internal/actor/gen/merge ./internal/actor/node ./internal/actor/run -count=1 -p 1
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --tla-out /tmp/tla-check   # byte-diff vs committed
go run ./cmd/hookspurity ./...
go run ./cmd/nibboundary ./nib/...
go run ./scripts/check-go-quality.go
```
