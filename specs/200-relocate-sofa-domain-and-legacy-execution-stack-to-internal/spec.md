# Feature Specification: Relocate sofa Domain and Legacy Execution Stack to internal (Slice 200)

**Feature Branch**: `200-relocate-sofa-domain-and-legacy-execution-stack-to-internal`
**Status**: Implemented
**Stage**: Stage 13 — Phase C (business/legacy execution stack reverse extraction)
**Depends on**: Slice 197 (`nib` sandbox runtime), Slice 199 (strip cty/hcl/golden from mixed `nib` runtime packages)

## Problem Statement

Stage 12 first extracted the distributed substrate into a top-level `nib/` tree but, to keep the
repository compiling, it also dragged sofa's HCL/DAG/Git/MCP business packages and the legacy
`NodeActor` / `WorkerDaemon` / `Executor` execution stack along with it. That business pollution
forces `nib/...` to transitively import `golden`, `hashicorp/hcl`, `zclconf/go-cty` and
`sofa/internal`, which is exactly the reverse dependency that the `[NIB001]` boundary gate (and the
upcoming `[NIB002]` HCL/DAG gate) forbids. `nib` cannot become a zero-DAG / zero-HCL / zero-Git
standalone worker substrate until those packages are moved back to `sofa/internal/`.

## Scope

### In Scope

Pure, behavior-preserving structural relocation only: move directories, fix `import` paths and place
transitional `type` aliases. The relocation map (per design doc §2.2) is:

1. `nib/actor/run` → `internal/actor/run` (DAG advance, `after_chain`, `work_promotion`,
   `publication`, cty hooks).
2. `nib/actor/config`, `nib/actor/mergeapi` → `internal/actor/{config,mergeapi}`.
3. `nib/actor/node` (old hand-written `NodeActor`) → `internal/legacy/node` (the pre-existing
   `internal/actor/node` test-only mirror and its `sofahooks` subpackage are folded in).
4. `nib/worker/daemon`, `nib/worker/executor` → `internal/legacy/worker/{daemon,executor}`.
5. `nib/{config,module,plan,variableschema,hcloverride}` → `internal/{config,module,plan,variableschema,hcloverride}`.
6. `nib/{sandbox,harness,mcp,tool}/spec`, `nib/tool/gotool`, `nib/spec/{condition,cty,sandbox_runtime}.go`
   → `internal/{sandbox,harness,mcp,tool}/spec`, `internal/tool/gotool`, `internal/spec`.
7. `nib/provider` HCL parts (`schema.go`, `json_codec.go`, `config.go`) → `internal/provider`.
8. `nib/gitx`, `nib/actor/mcpjournal`, `nib/mcpserver` → `internal/git/substrate`,
   `internal/actor/mcpjournal`, `internal/mcpserver`.
9. `nib/server` (sofa Run/Plan/Vars/MCP routes) and `nib/examples/minimal_domain` →
   `internal/server`, `internal/examples/minimal_domain`.

### Mixed-Package Splits (HCL-agnostic subset stays in `nib`, HCL/cty moves to `internal`)

- `nib/sandbox/spec`: pure DTOs/constants/validators (`schema_pure.go`, `demand.go`,
  `mount_budget.go`, `kata_host_mounts.go`) remain; the HCL `SandboxBlock` schema moves to
  `internal/sandbox/spec/schema_block.go`; `internal/sandbox/spec/alias.go` re-exports the pure types.
- `nib/harness/spec`: pure `HarnessConfig` (`config.go`, no `Options`, no cty/golden) remains; the HCL
  `HarnessBlock` and cty `Options` move to `internal/harness/spec`; the internal config carries
  `Pure()` / `HarnessConfigFromPure` adapters.
- `nib/tool/gotool`: pure `ValidateDependency` remains; AST/cty analysis moves to
  `internal/tool/gotool`.
- `nib/provider`: pure `RetryPolicy` (`retry.go`) remains; HCL schema/json codec/config move to
  `internal/provider`.
- `nib/gitx`: the Git branch ledger moves to `internal/git/substrate/ledger.go` while keeping the
  `package gitx` name so `internal/git` brand-bound wrappers keep their existing signatures.

### Out of Scope / Forbidden Areas

- **No behavior change** (iron rule #2): no scheduling algorithm, Actor state machine or business
  logic may be modified during the move; only directory moves, `import` fixes and transitional
  `type` aliases are allowed.
- Do not touch the pure base assets that remain in `nib/` (`sched`, `sysinfo`, `devicehealth`,
  `actor/registry`, `actor/gen/registry`, `brand`, `protocol`, `daprhost`, `actorrt`, `actorspec`,
  `specgen`, `actor/relay`, `blob`, `redact`, `checkpoint`, `artifact`, `sandbox/runtime`,
  `harness`, `tool/runtime`, `session`, `model`).
- **Parallel sibling isolation**: do NOT touch `nib/specgen/**` or `cmd/sofa-spec-gen/**`
  (owned by parallel slice 198).
- Do not modify `web/**`.

## Requirements

- **FR-200-1**: Every package listed in the relocation map exists at its `internal/...` target and
  no longer exists under `nib/...`.
- **FR-200-2**: All `import` paths across `cmd/...`, `internal/...`, `tests/...` and `examples/...`
  are rewritten to the new locations; `go build ./...` succeeds.
- **FR-200-3**: Mixed packages keep their HCL-agnostic pure subset in `nib/` and expose it to
  `internal/` via real Go type aliases / `.Pure()` adapters, with no duplicated behavior.
- **FR-200-4**: `go list -deps ./nib/...` shows zero `github.com/lonegunmanb/golden`,
  zero `github.com/hashicorp/hcl`, zero `github.com/zclconf/go-cty`, and zero
  `sofa/internal` / `sofa/cmd` / `sofa/tools` dependencies.
- **FR-200-5**: The dependency snapshot (`tests/arch/testdata/nib_dependency_snapshot.json`) and its
  arch test reflect the now-empty `nib` coupling, and the `nibboundary` fixture paths still target
  the `nib` parser.

## Acceptance Criteria

1. `go list -deps ./nib/...` confirms all remaining `nib` packages are free of `golden`, `hcl/v2`,
   `go-cty`, and `internal/...` imports.
2. Existing unit and integration tests pass unchanged in behavior; the Stage A chaos baseline gate
   is not weakened.
3. `go run ./scripts/check-go-quality.go` passes (gofmt, `go vet ./...`, `nibboundary ./nib/...`,
   `golangci-lint` with `funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`,
   `bodyclose`, `durationcheck`, `nolintlint`, and `go test ./... -count=1 -p 1`).
4. `nib/specgen/**` and `cmd/sofa-spec-gen/**` are byte-for-byte untouched versus the pre-slice tree.
