# Tasks - Slice 197

## Phase 1 - Red test

- [x] T001 Add `tests/arch/stage13_slice197_test.go` enforcing the registry/domain import cut,
      the runtime `sandboxspec.AllocatedDevice` selector cut, and no old device import in the
      contract/generated registry package.
- [x] T002 Run the new architecture test and confirm it fails only because the old registry
      imports and runtime selectors are still present.

## Phase 2 - Structural migration

- [x] T003 Migrate `nib/actor/registry/types.go` and `actor.go` to `nib/model.AllocatedDevice`.
- [x] T004 Migrate `nib/actor/registry/domain/logic.go` to `nib/model.AllocatedDevice`.
- [x] T005 Migrate `nib/sandbox/runtime/spec.go` and `host.go` to
      `nib/model.AllocatedDevice`, retaining unrelated sandbox-spec imports.
- [x] T006 Run `gopls imports -w`/`gopls check` on touched Go files and confirm no diagnostics.
- [x] T007 Run the architecture test green plus registry/domain/runtime targeted unit tests.

## Phase 3 - Generated and formal artifacts

- [x] T008 Regenerate `nib/actor/gen/registry` with `cmd/sofa-spec-gen`; verify no hand edits.
- [x] T009 Regenerate all TLA+ artifacts, compare byte-for-byte with the committed files, and
      confirm `ProcessRegistry`/`MergeRegistryCluster` lock state counts are unchanged.
- [x] T010 Attempt `scripts/verify-tla.sh`; if the sandbox lacks podman/docker, record the
      host-side limitation and compile the formal test packages instead.

## Phase 4 - Gates and delivery

- [x] T011 Regenerate `tests/arch/testdata/nib_dependency_snapshot.json` and review the diff.
- [x] T012 Run `go run ./cmd/hookspurity ./nib/...`, `go run ./cmd/nibboundary ./nib/...`, and
      targeted `go test` suites.
- [x] T013 Run `go run ./scripts/check-go-quality.go` to completion.
- [x] T014 Verify forbidden/parallel-owned paths are untouched and write
      `/.sofa/artifacts/summary.md`.
