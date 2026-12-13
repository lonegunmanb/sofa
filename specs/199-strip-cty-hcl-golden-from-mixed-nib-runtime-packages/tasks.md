# Tasks: Slice 199

## Artifact decoupling
- [x] T001 Add `internal/artifact/import_spec.go` with cty JSON codec
- [x] T002 Strip `ImportSpec`/`json.go` from `nib/artifact`
- [x] T003 Repoint `Issue` to `nib/model` and aliases to `internal/artifact`

## Spec taint decoupling
- [x] T004 Remove `EvalTolerationsValue` from `nib/spec/taints.go`
- [x] T005 Add `internal/spec/taints_cty.go` and delegate alias
- [x] T006 Move cty taint tests into `internal/spec`

## Harness lock decoupling
- [x] T007 Extract `parseStaticHarnessConfig` + plugin scanning to `internal/harness`
- [x] T008 Export pure lock helpers from `nib/harness`
- [x] T009 Update internal project/CLI lock callers

## Harness runtime decoupling
- [x] T010 Add `internal/harness/options_cty.go`
- [x] T011 Add pure `ProviderInput` adapter and update callers/tests
- [x] T012 Remove cty imports from `nib/harness/runtime/client.go`

## Tool runtime decoupling
- [x] T013 Add pure `ToolSpecDTO` + `PayloadValidator`
- [x] T014 Rewire `ToolBinding`/`InvocationResult`/`Compiler` to DTOs
- [x] T015 Implement `internal/tool/cty_validator.go`
- [x] T016 Add `plan.ToolSpec.RuntimeDTO()` and update callers
- [x] T017 Move/adapt tool runtime tests

## Verification
- [x] T018 Run targeted package tests
- [x] T019 Run `go run ./scripts/check-go-quality.go`
- [x] T020 Write `summary.md`
