# Tasks: Slice 183 — `nib/actor/registry` and Formal Alignment

## Phase 1 — Red: Characterization and Contract Tests

- [ ] T001 Extend `tools/linters/hookspurity/analyzer_test.go` with a `nib/actor/<name>/domain` scope
      fixture proving HP001–HP005 run on the moved tree and a negative case proving a non-domain nib
      package is skipped.
- [ ] T002 Add the specgen substrate-import test: `GenerateGo` with default options keeps emitting the
      `internal/actorrt` / `internal/protocol` imports, and with the nib substrate override emits
      `nib/actorrt` / `nib/protocol` while every rendered body stays identical.
- [ ] T003 Confirm the pre-move `ProcessRegistryActor` behavioral baseline is green
      (`go test ./internal/actor/registry/... ./internal/actor/gen/registry/... -count=1`).

## Phase 2 — Green: `nib/actor/registry`

- [ ] T004 Create `nib/actor/registry` with `types.go`, `scheduler.go` and the legacy `actor.go`, moving
      the whole body verbatim and rewriting imports to `nib/*`.
- [ ] T005 Move `registry_test.go`, `scheduler_test.go` and `attributes_internal_test.go` into
      `nib/actor/registry`, rewriting their imports to `nib/*`.
- [ ] T006 Create `nib/actor/registry/domain` from `internal/actor/gen/registry/domain` with imports
      rewritten to `nib/actor/registry`, `nib/devicehealth`, `nib/spec`, `nib/sandbox/spec`, `nib/sched`.
- [ ] T007 Create `nib/actor/registry/gen/registry` with `actor.go`, `effects.go`, `logic.go`, `types.go`,
      `domain_iface.gen.go` and `process_registry_actor.gen.go`, plus `registry_test.go`,
      `scheduler_test.go` and `issue49_regression_test.go`, all with nib imports.
- [ ] T008 Keep `internal/actor/gen/registry/formal_tlc_test.go` in place (formal tag, imports
      `internal/specgen`/`internal/tlcrunner`) and point its ledger Go-file list at the nib location.

## Phase 3 — Facades for existing call sites

- [ ] T009 Replace `internal/actor/registry` with `registry_alias.go` real aliases plus const/var
      forwards and one-line function forwards.
- [ ] T010 Replace `internal/actor/gen/registry` with a real-alias facade over the nib generated package.
- [ ] T011 Replace `internal/actor/gen/registry/domain` with a real-alias facade over the nib domain.

## Phase 4 — Toolchain alignment

- [ ] T012 Extend `tools/linters/hookspurity/analyzer.go` `isTargetDomainPkg` to `nib/actor/*/domain`.
- [ ] T013 Add `GoGenOptions.SubstrateImports` to `nib/specgen/gen_go.go` and a nib substrate map for
      generated code that lands under `nib/`.
- [ ] T014 Align `cmd/sofa-spec-gen`: nib scan root in `scanGeneratedPackages`, name-driven target
      resolution, and nib substrate imports for nib targets.
- [ ] T015 Retarget `contracts/actors/registry_spec.go` and `contracts/actors/merge_registry_compose.go`
      imports/doc comments to the nib packages without touching any directive.
- [ ] T016 Align `.github/workflows/formal-actor-specs.yml` path triggers and the hook purity step.

## Phase 5 — Verification and Documentation

- [ ] T017 `gofmt -w` every touched package; no formatting drift remains.
- [ ] T018 `go build ./...` and `go vet ./...` pass.
- [ ] T019 `go test ./nib/actor/registry/... ./internal/actor/registry ./internal/actor/gen/registry/...
      ./internal/actor/gen/merge ./internal/actor/node ./internal/actor/run -count=1 -p 1` passes.
- [ ] T020 Regenerating `ProcessRegistry.{tla,cfg}` and `MergeRegistryCluster.{tla,cfg}` from the
      retargeted specs reproduces the committed artefacts byte for byte, so `proofs.lock.json` is
      unchanged.
- [ ] T021 `go run ./cmd/hookspurity ./...` reports zero findings and
      `go run ./cmd/nibboundary ./nib/...` reports zero `[NIB001]`.
- [ ] T022 `go run ./scripts/check-go-quality.go` passes.
- [ ] T023 Confirm no changes under `internal/session/**`, `nib/session/**`,
      `internal/worker/daemon/**`, `nib/worker/executor/**`, `web/**`,
      `verification/tla/generated/**`, or `MergeActor` semantics.
- [ ] T024 Write the concise implementation summary with verification evidence to
      `/.sofa/artifacts/summary.md`.
