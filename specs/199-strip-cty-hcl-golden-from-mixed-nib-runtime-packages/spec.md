# Feature Specification: Strip cty/hcl/golden from Mixed nib Runtime Packages (Slice 199)

**Feature Branch**: `199-strip-cty-hcl-golden-from-mixed-nib-runtime-packages`
**Status**: Implemented
**Stage**: Stage 13 — Phase C (business/legacy execution stack reverse extraction)
**Depends on**: Slice 196 (`nib/model`)

## Problem Statement

After Stage 12, five nominally domain-agnostic `nib` runtime packages still carry HCL,
`cty`, or `golden` code that leaked in from the sofa planning layer:

- `nib/artifact` (`ImportSpec.Sources cty.Value`, `ctyjson` JSON codec)
- `nib/harness` (`parseStaticHarnessConfig(*golden.HclBlock)` inside plugin locking)
- `nib/harness/runtime` (`MarshalHarnessOptions(cty.Value)` and `stringMapFromCty`)
- `nib/tool/runtime` (`plan.ToolSpec`, `cty.Value` bindings, `ctyjson.UnmarshalType`)
- `nib/spec` (`EvalTolerationsValue(cty.Value, ...)`)

These dependencies prevent `nib` from becoming a zero-DAG / zero-HCL / zero-Git
standalone worker substrate and block the later `[NIB002]` lint gate.

## Scope

### In Scope

1. Move `ImportSpec` (with `cty.Value` sources) and the `ctyjson` codec from
   `nib/artifact` to `sofa/internal/artifact`; keep only pure Go `ArtifactSpec`
   and path helpers in `nib/artifact`.
2. Extract `parseStaticHarnessConfig(*golden.HclBlock)` and the HCL-driven plugin
   scanning entry point into `sofa/internal/harness`; keep the pure
   `plugins.lock.json` data model, validation and OpenPGP verification in
   `nib/harness`.
3. Move `MarshalHarnessOptions(cty.Value)` and `stringMapFromCty` to
   `sofa/internal/harness/options_cty.go`; `nib/harness/runtime` accepts only
   `[]byte` JSON and `map[string]string`.
4. Replace `nib/tool/runtime`'s `plan.ToolSpec` / `cty.Value` binding surface with
   a pure `ToolSpecDTO` plus an injected payload validator; the cty implementation
   lives in `sofa/internal/tool`.
5. Move `EvalTolerationsValue(cty.Value, ...)` to `sofa/internal/spec`; the pure
   taint primitives stay in `nib/model` and are re-exported from `nib/spec`.

### Out of Scope / Forbidden Areas

- No runtime semantic change (OpenPGP lock verification, out-of-band tool IPC,
  streaming redaction, harness option serialization, taint evaluation results).
- No changes to `nib/actor/registry/**`, `nib/actor/gen/registry/**`,
  `contracts/actors/registry_spec.go`, `nib/sandbox/runtime/**` (parallel s197),
  or `tests/chaos/**`.
- No relocation of the remaining HCL schema packages (`nib/harness/spec`,
  `nib/config`, `nib/module`, `nib/plan`, `nib/tool/spec`, `nib/tool/gotool`,
  `nib/spec/{condition,cty,sandbox_runtime}.go`); those belong to Slice 200.

## Requirements

- **FR-199-1**: `nib/artifact` must no longer import `cty` or `cty/json`.
- **FR-199-2**: `nib/harness` must expose pure lockfile validation; HCL parsing of
  `harness` blocks moves to `internal/harness`.
- **FR-199-3**: `nib/harness/runtime.SessionConfig` must carry only
  `HarnessOptionsJSON []byte` and `ProviderConfig.Headers map[string]string`.
- **FR-199-4**: `nib/tool/runtime.ToolBinding` must carry `ToolSpecDTO` (pure Go +
  `json.RawMessage`) and an injected `PayloadValidator`; cty decoding, constraint
  validation, quote-path checks and postconditions live in `internal/tool`.
- **FR-199-5**: `nib/spec.EvalTolerationsValue` is removed; `internal/spec`
  provides the cty-based evaluator and preserves identical unknown/null/list
  semantics.
- **FR-199-6**: Existing tests continue to pass; no behavior regression.

## Acceptance Criteria

1. The targeted HCL/cty logic no longer lives in the listed `nib` files; the
   corresponding implementation and unit tests live under `sofa/internal/`.
2. `go run ./scripts/check-go-quality.go` passes: gofmt, `go vet ./...`,
   `nibboundary ./nib/...`, `golangci-lint` (`funlen <= 80`, `gocognit <= 30`,
   `errorlint`, `nilerr`, `noctx`, `bodyclose`, `durationcheck`, `nolintlint`)
   and `go test ./... -count=1`.
3. Forbidden parallel-sibling paths are untouched.
4. Residual transitive HCL imports that require Slice 200 (or s197-owned
   packages) are documented explicitly in `summary.md`.
