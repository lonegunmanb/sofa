# Slice 200 — Relocate sofa Domain and Legacy Execution Stack to `internal`

## Outcome

All HCL/DAG/Git/MCP sofa business packages and the legacy `NodeActor` / `WorkerDaemon` /
`Executor` execution stack that Stage 12 had leaked into `nib/` are back under `sofa/internal/`.
`nib/` now contains only the pure distributed substrate plus HCL-agnostic DTO packages. This was a
pure structural relocation: directory moves, `import` rewrites and transitional `type` aliases only.
No scheduling algorithm, Actor state machine or business behavior was changed.

`go list -deps ./nib/...` resolves with **zero** `golden`, `hashicorp/hcl`, `zclconf/go-cty`,
`sofa/internal`, `sofa/cmd` or `sofa/tools` dependencies (32 remaining `nib` packages).

## Relocation Map

| From (`nib/...`) | To (`internal/...`) |
| :--- | :--- |
| `actor/run` | `actor/run` |
| `actor/config`, `actor/mergeapi` | `actor/{config,mergeapi}` |
| `actor/node` (+ old `internal/actor/node` mirror, `sofahooks`) | `legacy/node` |
| `worker/daemon`, `worker/executor` | `legacy/worker/{daemon,executor}` |
| `config`, `module` (+`module/spec`), `plan`, `variableschema`, `hcloverride` | `config`, `module`, `plan`, `variableschema`, `hcloverride` |
| `sandbox/spec` (HCL block), `harness/spec` (HCL block), `mcp/spec`, `tool/spec` | `{sandbox,harness,mcp,tool}/spec` |
| `tool/gotool` (AST/cty analysis) | `tool/gotool` |
| `spec/{condition,cty,sandbox_runtime}.go` | `spec` |
| `provider` (HCL schema/json/config) | `provider` |
| `gitx` | `git/substrate` (`package gitx` retained) |
| `actor/mcpjournal` | `actor/mcpjournal` |
| `mcpserver` | `mcpserver` |
| `server` | `server` (merged over the prior alias shell) |
| `examples/minimal_domain` | `examples/minimal_domain` |

## Mixed-Package Splits (HCL-agnostic subset stays in `nib`)

- `nib/sandbox/spec`: pure DTOs/constants/validators (`schema_pure.go`, `demand.go`,
  `mount_budget.go`, `kata_host_mounts.go`) stay; `SandboxBlock` HCL schema moved to
  `internal/sandbox/spec/schema_block.go`. `internal/sandbox/spec/alias.go` re-exports the pure types,
  constants, and helpers as real Go aliases; `nib/spec/schema_pure.go` exposes a
  `ValidateConstraintAttribute` wrapper and an internal `normalizeSchedulingOperator` keeps behavior
  identical.
- `nib/harness/spec`: pure `HarnessConfig` (`config.go`, no `Options`, no cty/golden) stays; HCL
  `HarnessBlock` + cty `Options` moved to `internal/harness/spec`. `internal HarnessConfig` gained
  `.Pure()` and `HarnessConfigFromPure(...)`; planner/runner/harness-lock callers now pass `.Pure()`.
- `nib/tool/gotool`: pure `ValidateDependency` stays; AST/cty analysis moved to
  `internal/tool/gotool`.
- `nib/provider`: pure `RetryPolicy` (`retry.go`) stays; HCL schema/json codec/config moved to
  `internal/provider`; `internal/provider/retry.go` aliases the pure types.
- `nib/gitx`: the ledger moved to `internal/git/substrate/ledger.go` while keeping `package gitx`, so
  `internal/git` brand-bound wrappers keep their signatures unchanged.

## Tests and Boundary Gates

- Moved `nib/sandbox/spec/schema_driver_test.go` to `internal/sandbox/spec`.
- Removed the obsolete `TestExampleImportsNoSofaInternals` firewall (the minimal-domain example now
  legitimately imports `internal/server`) and its unused `path/filepath` import.
- Restored `tools/linters/nibboundary/analyzer_test.go` fixtures to their `nib/...` target paths.
- Replaced the coupling assertion with `TestNibHasZeroHCLAndLegacyCoupling` (asserts every `nib`
  package has an empty `Targets` set) and regenerated
  `tests/arch/testdata/nib_dependency_snapshot.json`.
- Fixed `ST1019` (duplicate `internal/spec` import alias) in `internal/worker/spec/schema.go` by
  consolidating `nibspec` into `corespec`.
- Formatted all affected files (`gofmt`); `git ls-files '*.go' | xargs gofmt -l` is empty.

## Verification

- `go build ./...`: PASS
- `go vet ./...`: PASS
- `go list -deps ./nib/...` grep for `golden|hashicorp/hcl|zclconf/go-cty|sofa/internal|sofa/cmd|sofa/tools`: empty
- `go run ./cmd/nibboundary ./nib/...`: PASS
- `go run ./cmd/hookspurity ./nib/...`: PASS
- `golangci-lint run ./nib/... ./cmd/... ./internal/... ./pkg/... ./scripts/... ./tools/... ./verification/...`: 0 issues
  (`funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`, `durationcheck`,
  `nolintlint` require-specific + require-explanation)
- `go run ./scripts/check-go-quality.go`: PASS (gofmt, vet, nibboundary, golangci-lint on the three
  targets, and full `go test ./... -count=1 -p 1`; all packages `ok`).
- Build-tagged compilation: `go test -tags=formal -c` for `internal/actor/gen/merge`,
  `internal/actor/gen/registry`, `internal/specgen`, and `go test -tags=chaos -c ./tests/chaos`: PASS.

## Formal / Chaos Status

Only `import` paths changed in formal/chaos-tagged files; no formal model logic changed. Containerized
`tlc2.TLC` (`scripts/verify-tla.sh`) requires a Docker/Podman/TLC daemon that is unavailable inside
this Podman sandbox, so host-side TLC execution was not run here. Compilation of the formal and chaos
build tags is verified.

## Isolation

- `nib/specgen/**` and `cmd/sofa-spec-gen/**` (parallel slice 198): byte-for-byte unchanged versus the
  pre-slice base `ebf33f1` (empty `git diff --stat`).
- `web/**`: unchanged (empty `git diff --stat`).
- No `//nolint` was added and no production test backdoor was introduced.

## QC Rework (Round 1)

Three accepted blockers from the round-1 review were repaired without touching relocation scope or
behavior beyond restoring the pre-split contracts:

- **QC-001 — Integration tag build.** The three installer call sites in
  `internal/worker/runner/claude_plugin_integration_test.go` and
  `internal/worker/runner/codex_plugin_integration_test.go` now pass
  `harnessSpec.HarnessConfig{...}.Pure()` to `Installer.Prepare`, matching the pure
  `nib/harness/spec.HarnessConfig` signature. `go test -tags=integration -exec /bin/true
  ./internal/worker/runner` compiles.
- **QC-002 — Slice 197 guard.** `tests/arch/stage13_slice197_test.go` again scans for
  `github.com/lonegunmanb/sofa/nib/sandbox/spec`, so direct use of the still-exported
  `spec.AllocatedDevice` alias is rejected in registry/runtime code. `go test ./tests/arch -run
  TestSlice197 -count=1` passes.
- **QC-003 — Options validation boundary.** New `prepareHarnessPlugin` helper validates the full
  internal `HarnessConfig` (including cty `Options`) with the original installer ordering
  (`ctx`, `platform.Validate`, full config validation) before projecting with `Pure()`. Host,
  container and node-preparation paths all route through it. Focused tests in
  `internal/worker/runner/host_launcher_test.go` assert that malformed options fail with
  `harness options must be an object or map` before plugin lookup on both host and container
  launchers.

Re-verified after the repairs: `go build ./...`, `go vet ./...`, and
`go run ./scripts/check-go-quality.go` PASS; `go test -tags=formal -c` for
`internal/actor/gen/{merge,registry}` and `internal/specgen`, plus `go test -tags=chaos -c
./tests/chaos`, compile PASS. Host-side TLC/container execution remains unavailable in this
sandbox and is unchanged from the original slice result.
