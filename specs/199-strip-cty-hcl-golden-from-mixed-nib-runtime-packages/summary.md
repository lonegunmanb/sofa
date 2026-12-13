# Slice 199 — Strip cty/hcl/golden from Mixed nib Runtime Packages

## Outcome

The HCL/`cty`/`golden` logic in the five mixed `nib` runtime packages now lives
under `sofa/internal/`; the `nib` packages expose only pure Go DTOs,
`json.RawMessage`, and injected interfaces. Zero direct `golden`/`hcl`/`cty`
imports remain in any of the five target packages.

## Changes

- `nib/artifact`: removed `ImportSpec` (`cty.Value`) and the `ctyjson` wire codec;
  moved them to `internal/artifact/import_spec.go` with path helpers. `Issue` now
  aliases `nib/model.Issue`. `internal/worker/spec` aliases the moved type.
- `nib/spec`: removed `EvalTolerationsValue`; added
  `internal/spec/taints_cty.go` and kept the cty test under `internal/spec`.
- `nib/harness`: pure `plugins.lock.json` model, validation and OpenPGP
  verification remain. `LockPlugins`, module scanning and
  `parseStaticHarnessConfig(*golden.HclBlock)` moved to
  `internal/harness/hcl_init.go`; minimal lock helpers are exported from
  `nib/harness` for the internal scanner. Lock tests moved to `internal/harness`.
- `nib/harness/runtime`: `MarshalHarnessOptions` and `stringMapFromCty` moved to
  `internal/harness/options_cty.go`. `MaterializeProviderConfig` now accepts the
  pure `ProviderInput` (`Headers map[string]string`); the cty adapter lives in
  `internal/harness`.
- `nib/tool/runtime`: added pure `ToolSpecDTO`, `PostconditionDTO`,
  `QuoteContext` and `PayloadValidator`. `ToolBinding` and `InvocationResult`
  use `json.RawMessage`; cty schema derivation, input/output constraint
  validation, quote-path checks and postconditions are implemented in
  `internal/tool/ctyvalidator` and injected by `internal/worker/runner`,
  `internal/action/runtime` and the tests. `nib/plan.ToolSpec.RuntimeDTO()`
  bridges planned specs.
- `tests/arch/testdata/nib_dependency_snapshot.json` updated intentionally for
  the new `internal/harness`, `internal/tool/ctyvalidator` and
  `internal/artifact` nodes.

## Verification

- `go build ./...`: PASS
- `go vet ./...`: PASS
- `go run ./cmd/nibboundary ./nib/...`: PASS
- `golangci-lint` on touched packages (`.golangci.yml`, `funlen <= 80`,
  `gocognit <= 30`, errorlint/nilerr/noctx/bodyclose/durationcheck/nolintlint):
  0 issues.
- `go run ./scripts/check-go-quality.go`: PASS (gofmt, vet, nibboundary,
  golangci-lint, `go test ./... -count=1 -p 1`).
- Behaviour tests preserved: tool execution/IPC/streaming, harness startup,
  artifact validation/service, taint evaluation, trap probe output
  classification and dependency snapshot all pass.

## Residual transitive HCL dependencies (deferred)

`go list -deps` still shows HCL/`cty` transitively for four targets; the direct
imports are gone and the remaining edges are owned by later slices or forbidden
parallel work:

- `nib/harness`: via `nib/harness/spec`, `nib/config` and `nib/module`
  (`CanSatisfyHarnessLock` still takes the planned `HarnessConfig`). Slice 200
  relocates these packages.
- `nib/harness/runtime`: via `nib/sandbox/runtime` and
  `nib/harness/installer`; `nib/sandbox/runtime` is owned by parallel slice 197
  and must not be touched here.
- `nib/tool/runtime`: via `nib/sandbox/runtime` (s197), `nib/tool/gotool` and
  `nib/harness/runtime`. Slice 200 moves `nib/tool/gotool`; the sandbox runtime
  edge is s197-owned.
- `nib/spec`: via `nib/spec/{condition,cty,sandbox_runtime}.go`, which Slice 200
  moves to `internal/spec`.
- `nib/artifact`: fully clean (no transitive `golden`/`hcl`/`cty`).

No runtime semantics were changed, and no forbidden path
(`nib/actor/registry/**`, `nib/actor/gen/registry/**`,
`contracts/actors/registry_spec.go`, `nib/sandbox/runtime/**`, `tests/chaos/**`)
was modified.
