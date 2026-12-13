# Tasks: Slice 201 - [NIB002] HCL/DAG-Agnostic Boundary Gate

## Tests first (Red)
- [x] T001 Add failing `[NIB002]` negative-case tests for direct `golden`, `hcl/v2`, `go-cty/cty` and `go-cty/cty/json` imports
- [x] T002 Add failing `[NIB002]` positive-case tests for stdlib, `nib/...`, `sofa/pkg/...`, non-HCL third-party and `hashicorp/hclog` prefix-boundary imports
- [x] T003 Add `testdata` fixtures under `tools/linters/nibboundary/testdata/src` and a fixture-driven test
- [x] T004 Confirm the new `[NIB002]` tests fail before the analyzer rule exists

## Analyzer implementation (Green)
- [x] T005 Add `msgNIB002` with the exact design-doc Section 2.3 diagnostic text
- [x] T006 Add boundary-aware `hclDAGRoots` / `isHCLDAGImport` for `golden`, `hashicorp/hcl` and `zclconf/go-cty`
- [x] T007 Report `[NIB001]` and `[NIB002]` per import without changing `[NIB001]` semantics
- [x] T008 Keep `scripts/check-go-quality.go` executing `nibboundary ./nib/...`

## Nib cleanliness
- [x] T009 Replace the test-only `go-cty` option marshalling in `nib/harness/runtime/bridge_test.go` with `encoding/json`
- [x] T010 Confirm `go run ./cmd/nibboundary ./nib/...` reports zero diagnostics

## Architecture snapshot
- [x] T011 Add the `git` tracked target and direct `[NIB002]` assertions to `tests/arch/nib_deps_snapshot_test.go`
- [x] T012 Regenerate `tests/arch/testdata/nib_dependency_snapshot.json`

## Verification and closure
- [x] T013 `go test ./tools/linters/nibboundary/...` passes
- [x] T014 `go test ./tests/arch -run 'TestNib' -count=1` passes
- [x] T015 `go run ./scripts/check-go-quality.go` passes
- [x] T016 Verify `nib/specgen/**` and `cmd/sofa-spec-gen/**` are untouched
- [x] T017 Write `summary.md`

## QC rework (round 1)
- [x] T018 Move `PreviousEpochReference` and the tool-name constants into git-free `nib/session/previous_epoch.go`
- [x] T019 Move the previous-epoch changed-files/file/diff/artifact handlers into `internal/session/previous_epoch_tools.go`
- [x] T020 Mount the handlers through `sofaPreviousEpochWorkProtocolExtension` and remove nib's direct wiring
- [x] T021 Add `nib/session` `TestProductionFilesNeverInvokeGit` guarding `os/exec` and literal `git`
- [x] T022 Add `TestWorkProtocolToolsMountsPreviousEpochExtension` proving Work sessions still receive the tools
- [x] T023 Split `[NIB002]` roots from the Stage C Git assertion in `tests/arch/nib_deps_snapshot_test.go`
- [x] T024 Re-run the nibboundary, arch, affected package tests and `scripts/check-go-quality.go`
