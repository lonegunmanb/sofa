# Tasks: Slice 183 — `nib/actor/registry` and TLA+ Alignment

## Phase 1 — Red: Characterization and Tooling Contract Tests

- [x] T001 Keep the moved `ProcessRegistryActor` suites (`registry_test.go`, `scheduler_test.go`,
      `attributes_internal_test.go`) as the behavioral safety net and run them green against the
      `nib` location before switching callers.
- [x] T002 Add `nib/specgen/gen_go_module_imports_test.go` pinning that `GoGenOptions.ModuleImports`
      overrides the generated `actorrt`/`protocol` import paths while leaving the default output
      untouched.
- [x] T003 Add `cmd/sofa-spec-gen/main_test.go` `TestResolveActorGoPackageFindsNibGenTree` pinning that
      the resolver finds `nib/actor/gen/<name>` and `TestCommittedRegistryActorResolvesToNibPackage`
      pinning zero drift for the committed registry actor.
- [x] T004 Extend the `hookspurity` analysistest import matrix with `nib/actorrt`, `nib/daprhost`, and
      `nib/actor/relay` findings plus `TestHooksPurity_NibDomainPackage` pinning that a
      `sofa/nib/actor/*/domain` package is a gate target.

## Phase 2 — Green: Move the registry substrate into `nib/`

- [x] T005 Create `nib/actor/registry` with the shared DTOs, `PlacementRejections`, capacity
      arithmetic, multi-dimensional scheduler, and the legacy hand-written actor surface
      (`types.go`, `scheduler.go`, `actor.go`).
- [x] T006 Create `nib/actor/registry/domain` with the pure reducer, event constructors, and scheduler
      projection (`state.go`, `logic.go`, `events.go`, `scheduler.go`) importing only `nib/*` leaves.
- [x] T007 Create `nib/actor/gen/registry` with the generated `process_registry_actor.gen.go`,
      `domain_iface.gen.go`, the hand-written `actor.go`/`effects.go`/`logic.go`/`types.go` glue, and
      the moved regression suites.
- [x] T008 Rewrite the moved import paths (`nib/actorrt`, `nib/protocol`, `nib/sched` aliased as
      `wontonsched`, `nib/spec`, `nib/sandbox/spec`, `nib/devicehealth`) and `gofmt -w` the moved
      files.
- [x] T009 Confirm `go list -deps ./nib/actor/...` contains no `sofa/internal`, `sofa/cmd`, or
      `sofa/tools` package and `go run ./cmd/nibboundary ./nib/...` exits 0.

## Phase 3 — Transitional facades

- [x] T010 Replace `internal/actor/registry` with `registry_alias.go` containing real type aliases,
      constant/variable re-exports, and forwarding functions to `nib/actor/registry`.
- [x] T011 Replace `internal/actor/gen/registry` with `registry_alias.go` containing real type
      aliases, constant/variable re-exports, and forwarding functions to `nib/actor/gen/registry`.
- [x] T012 Verify with `go build ./...` and `go vet ./...` that no `internal`/`server` call site
      needed rewriting, and confirm no `type X nibpkg.X` definition exists in either facade.

## Phase 4 — Tooling, codegen, and CI alignment

- [x] T013 Add `GoGenOptions.ModuleImports` to `nib/specgen/gen_go.go` and apply it in
      `goImportBlock` so generated code can target `nib/` module paths.
- [x] T014 Add `nibModuleImports` to `cmd/sofa-spec-gen/main.go` and re-run the Go backend with the
      resolved nib imports after `resolveActorGoPackage`; extend `scanGeneratedPackages` roots with
      `nib/actor` and `nib/actor/gen`.
- [x] T015 Retarget `contracts/actors/registry_spec.go` and `contracts/actors/merge_registry_compose.go`
      type-level anchors to `nib/actor/registry`; leave `merge_spec.go` and `publication_spec.go`
      bound to `internal/actor/merge`.
- [x] T016 Teach `tools/linters/hookspurity/analyzer.go` to match `/nib/actor/.../domain` targets and
      to forbid `nib/actorrt`, `nib/daprhost`, and `nib/actor/relay` imports in a domain package.
- [x] T017 Update `.github/workflows/formal-actor-specs.yml` path filters and run
      `go run ./cmd/hookspurity ./internal/actor/... ./nib/actor/...`.
- [x] T018 Update `scripts/verify-tla.sh` / `verify-tla.ps1` documentation and retarget the
      `formal_tlc_test.go` generated-file ledger to `nib/actor/gen/registry/*.gen.go`.
- [x] T019 Re-run `sofa-spec-gen --go-out nib/actor/gen/registry` and confirm both generated files and
      the `MergeActor`/`PublicationActor` outputs are byte-identical; delete the temporary facade
      generator under `scripts/tmp-facadegen`.

## Phase 5 — Formal verification and gates

- [x] T020 Regenerate `verification/tla/generated` (4 modules `.tla` + `.cfg`, `README.md`,
      `proofs.lock.json`) and confirm every file is byte-identical (zero semantic drift).
- [x] T021 Run `sofa-spec-gen ... --verify --check-lock` and confirm
      `check-lock: 4 model(s) match proofs.lock.json` before the containerised TLC step.
- [x] T022 Run the moved suites plus `internal/actor/merge`, `internal/actor/node`,
      `cmd/sofa-spec-gen`, `nib/specgen`, and `tools/linters/hookspurity` with `-count=1`.
- [x] T022b Fix `nib/specgen.qualifiedStructFields` to follow the transitional real-type-alias hop
      (`types.Unalias`) when a `//sofa:rpc` binding names an aliased request struct; without it the
      TLA+ backend failed closed with `request type *regtypes.ClaimSlotReq has no field LeaseKey` in
      `TestGenTLA_QualifiedRequestStruct` after the move.
- [x] T023 Run `go run ./cmd/hookspurity ./...`, `gofmt -l .`, `go vet ./...`,
      `go run ./cmd/nibboundary ./nib/...`, and `go run ./scripts/check-go-quality.go` green.
- [x] T024 Confirm no file under `internal/session/**`, `nib/session/**`,
      `internal/worker/daemon/**`, `nib/worker/executor/**`, `web/**`, or
      `internal/actor/gen/merge/**` was modified, and record the evidence in
      `/.sofa/artifacts/summary.md`.
