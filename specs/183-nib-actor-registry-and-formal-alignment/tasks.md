# Tasks: Slice 183 — `nib/actor/registry` and Formal Alignment

## Phase 1 — Red: Characterization and Contract Tests

- [x] T001 Extend `tools/linters/hookspurity/analyzer_test.go` with a `nib/actor/<name>/domain` scope
      fixture proving HP001–HP005 run on the moved tree and a negative case proving a non-domain nib
      package is skipped (`TestHooksPurity_NibActorDomainPackages` plus new nib matrix rows).
- [x] T002 Add the specgen substrate-import test: `GenerateGo` with default options keeps emitting the
      `internal/actorrt` / `internal/protocol` imports, and with the nib substrate override emits
      `nib/actorrt` / `nib/protocol` while every rendered body stays identical
      (`nib/specgen/gen_go_substrate_test.go`).
- [x] T003 Confirm the pre-move `ProcessRegistryActor` behavioral baseline is green
      (`go test ./internal/actor/registry/... ./internal/actor/gen/registry/... -count=1`).

## Phase 2 — Green: `nib/actor/registry`

- [x] T004 Create `nib/actor/registry` with `types.go`, `scheduler.go` and the legacy `actor.go`, moving
      the whole body verbatim and rewriting imports to `nib/*`.
- [x] T005 Move `registry_test.go`, `scheduler_test.go` and `attributes_internal_test.go` into
      `nib/actor/registry`, rewriting their imports to `nib/*`.
- [x] T006 Create `nib/actor/registry/domain` from `internal/actor/gen/registry/domain` with imports
      rewritten to `nib/actor/registry`, `nib/devicehealth`, `nib/spec`, `nib/sandbox/spec`, `nib/sched`.
- [x] T007 Create `nib/actor/registry/gen/registry` with `actor.go`, `effects.go`, `logic.go`, `types.go`,
      `domain_iface.gen.go` and `process_registry_actor.gen.go`, plus `registry_test.go`,
      `scheduler_test.go` and `issue49_regression_test.go`, all with nib imports.
- [x] T008 Keep `internal/actor/gen/registry/formal_tlc_test.go` in place (formal tag, imports
      `internal/specgen`/`internal/tlcrunner`) and point its ledger Go-file list at the nib location.

## Phase 3 — Facades for existing call sites

- [x] T009 Replace `internal/actor/registry` with `registry_alias.go` real aliases plus const/var
      forwards and one-line function forwards.
- [x] T010 Replace `internal/actor/gen/registry` with a real-alias facade over the nib generated package.
- [x] T011 Drop `internal/actor/gen/registry/domain` instead of keeping a facade: after T006 it had zero
      importers, and a `var ErrX = nibdomain.ErrX` forward in a package named `domain` under
      `internal/actor/` is an HP003 forbidden import by construction.

## Phase 4 — Toolchain alignment

- [x] T012 Extend `tools/linters/hookspurity/analyzer.go` `isTargetDomainPkg` to `nib/actor/*/domain` and
      add the nib relay/runtime packages to the forbidden-import set.
- [x] T013 Add `GoGenOptions.SubstrateImports` to `nib/specgen/gen_go.go` and a nib substrate map for
      generated code that lands under `nib/` (`NibSubstrateImports`, `NibActorRTImportPath`,
      `NibProtocolImportPath`).
- [x] T014 Align `cmd/sofa-spec-gen`: nib scan root in `scanGeneratedPackages`, name-driven target
      resolution (`resolveActorGoPackage` + `GoGeneratedFileNames`), and nib substrate imports for nib
      targets (`substrateImportsFor`).
- [x] T015 Retarget `contracts/actors/registry_spec.go` and `contracts/actors/merge_registry_compose.go`
      imports/doc comments to the nib packages without touching any directive (also
      `merge_spec.go` / `publication_spec.go`, which share the specgen import block).
- [x] T016 Align `.github/workflows/formal-actor-specs.yml` path triggers and the hook purity step.
- [x] T017 Teach the parser to unalias imported request/response structs (`types.Unalias` in
      `qualifiedStructFields`) so a frozen protocol type reached through a `type X = pkg.X` facade still
      reports its field shape to the TLA+ backend; without it `TestGenTLA_QualifiedRequestStruct`
      regressed on the alias migration.

## Phase 5 — Verification and Documentation

- [x] T018 `gofmt -w` every touched package; no formatting drift remains.
- [x] T019 `go build ./...` and `go vet ./...` pass.
- [x] T020 `go test ./nib/actor/registry/... ./internal/actor/registry ./internal/actor/gen/registry/...
      ./internal/actor/gen/merge ./internal/actor/node ./internal/actor/run -count=1 -p 1` passes.
- [x] T021 Regenerating `ProcessRegistry.{tla,cfg}` and `MergeRegistryCluster.{tla,cfg}` from the
      retargeted specs reproduces the committed artefacts byte for byte, so `proofs.lock.json` is
      unchanged (`--verify --check-lock` reports "5 model(s) match").
- [x] T022 `go run ./cmd/hookspurity ./...` reports zero findings and
      `go run ./cmd/nibboundary ./nib/...` reports zero `[NIB001]`.
- [x] T023 `go run ./scripts/check-go-quality.go` passes.
- [x] T024 Confirm no changes under `internal/session/**`, `nib/session/**`,
      `internal/worker/daemon/**`, `nib/worker/executor/**`, `web/**`,
      `verification/tla/generated/**`, or `MergeActor` semantics.
- [x] T025 Write the concise implementation summary with verification evidence to
      `/.sofa/artifacts/summary.md`.
