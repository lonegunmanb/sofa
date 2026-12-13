# Implementation Plan — Slice 196: extract zero-dependency `nib/model`

## Approach

Pure structural extraction (Stage B), no behavior change:

1. Add `nib/model` with only standard-library imports:
   - `task.go`: identity, task, resource, artifact DTOs, `TaskStatus`, `TaskID`.
   - `device.go`: `AllocatedDevice`.
   - `retry.go`: moved pure `RetryOverride`/`RetryPolicy` and helpers.
   - `taints.go`: moved pure taint primitives plus the shared `Issue` DTO.
2. Make the original sites thin compatibility layers:
   - `nib/spec/taints.go`: alias/forward taint primitives; keep cty `EvalTolerationsValue`.
   - `nib/spec/response.go`: `type Issue = model.Issue`; keep `ToolResponse`.
   - `nib/provider/retry.go`: aliases and one-line forwards.
   - `nib/sandbox/spec/schema.go`: `type AllocatedDevice = model.AllocatedDevice`.
3. Prove purity and behavior with new unit tests in `nib/model`.

## TDD Order

1. Write `nib/model` tests first: JSON round-trip, validation rejection cases, `TaskID`
   determinism, retry defaults/merge, taint grammar/normalization, `Issue` validation, and the
   stdlib-only dependency assertion.
2. Confirm they fail to compile/run because the package does not yet exist.
3. Implement the model types and compatibility aliases.
4. Re-run model tests, then the full quality gate.

## File Impact

- Create: `nib/model/task.go`, `nib/model/device.go`, `nib/model/retry.go`,
  `nib/model/taints.go`, and `nib/model/*_test.go`.
- Modify: `nib/spec/taints.go`, `nib/spec/response.go`, `nib/provider/retry.go`,
  `nib/sandbox/spec/schema.go`, and (via the documented `-update` flow)
  `tests/arch/testdata/nib_dependency_snapshot.json`.
- Never touch: `tests/chaos/**`, any `gen/` directory, scheduler/Actor logic.

## Risks and Mitigations

- Alias method sets: defining an alias does not permit new methods on the alias, so all methods
  live on the `nib/model` type; aliases inherit them. Verified by existing callers compiling.
- Import cycles: `nib/model` imports only stdlib; compatibility layers import `nib/model`.
- JSON drift: struct tags are copied verbatim and locked by round-trip tests.
- Oracle wording drift: the blueprint says `NormalizeTaints`; `nib/spec` keeps the historical
  `NormalizeTaintSet` name as a forward to `model.NormalizeTaints`.
