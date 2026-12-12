# Feature Specification: Domain-agnostic HCL core (`config` / `module` / `variableschema` / `provider` / `mcp` / `tool`)

**Feature Branch**: `178-nib-hcl-core-config-module-provider-mcp-toolspec`

**Created**: 2026-12-12

**Status**: Approved

**Input**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md`,
`docs/stage12/178-nib-hcl-core-config-module-provider-mcp-toolspec.md`,
`.specify/memory/constitution.md`, `scripts/check-go-quality.go`,
`tools/linters/nibboundary/analyzer.go`.

## Scope

Slice 178 is a pure structural extraction of the HCL foundation that `sofa` and `r42` share
one-to-one into the top-level `nib` substrate:

- `internal/config` -> `nib/config`
- `internal/module` -> `nib/module`
- `internal/variableschema` -> `nib/variableschema`
- `internal/provider` -> `nib/provider`
- `internal/mcp` and `internal/mcp/spec` -> `nib/mcp` and `nib/mcp/spec`
- `internal/tool/gotool` and `internal/tool/spec` -> `nib/tool/gotool` and `nib/tool/spec`

Every vacated `internal/` package keeps a **real Go type alias** facade (`type X = nibpkg.X`) plus
constant and function forwarding, so all existing sofa callers compile unchanged and behavior is
byte-for-byte identical. Slice 191 deletes these facades.

`internal/module/spec` is explicitly out of scope because it still imports `internal/worker/spec`;
`internal/planner` is also out of scope. The slice does not change HCL block names, attribute
names, decoding rules, validation messages, `golden` registration semantics, CLI output, REST/WS
JSON, `.sofaplan` handling, MCP contracts, TLA+ contracts, or `web/**`.

## Definitions

- **nib**: the domain-agnostic distributed-DAG substrate at
  `github.com/lonegunmanb/sofa/nib/...`. It must never import `sofa/internal/...`,
  `sofa/cmd/...`, or `sofa/tools/...` (`[NIB001]`).
- **Real type alias**: `type X = nibpkg.X`; never a defined type (`type X nibpkg.X`).
- **Facade package**: an `internal/...` package that only re-exports nib symbols.
- **Brand-aware config**: configuration discovery and `golden` base-config construction driven by a
  `nib/brand.Config` instead of hard-coded sofa literals.

## User Scenarios & Testing

### User Story 1 — HCL core is reusable outside sofa (Priority: P1)

A downstream engine such as `r42` can depend on the same configuration loader, module installer,
variable schema inspector, model-provider block, MCP server block and typed tool declarations
without importing any `sofa/internal` package.

**Acceptance**: `nib/config`, `nib/module`, `nib/variableschema`, `nib/provider`, `nib/mcp`,
`nib/mcp/spec`, `nib/tool/gotool` and `nib/tool/spec` compile and their full moved test suites pass
under `go test ./nib/...`; `go run ./cmd/nibboundary ./nib/...` reports no `[NIB001]` finding.

### User Story 2 — Configuration discovery is product-prefix aware (Priority: P1)

A caller passing a custom `brand.Config` gets that product's configuration file suffix, variable
file name and environment-variable prefix. Omitting the brand keeps exact sofa compatibility.

**Acceptance**: `nib/config.NewBaseConfigWithBrand` accepts `brand.Config` and derives
`DslFullName` / `DslAbbreviation` from `AppName` / `EnvVarPrefix` when the caller leaves them blank;
`nib/config.LoadDirectoryContextWithBrand` selects `*.<app-name>.hcl` files. `NewBaseConfig` and
`LoadDirectoryContext` continue to use `brand.DefaultSofa()` and therefore load `*.sofa.hcl`, use
`sofa` DSL names and preserve `SOFA_VAR_` behavior.

### User Story 3 — Existing sofa call sites keep compiling (Priority: P1)

Every sofa package that imports `internal/config`, `internal/module`, `internal/variableschema`,
`internal/provider`, `internal/mcp`, `internal/mcp/spec`, `internal/tool/gotool` or
`internal/tool/spec` continues to compile with zero source edits and identical behavior.

**Acceptance**: `go build ./...` succeeds with no call-site edits outside the moved packages and
their facades; `internal/module/spec` and `internal/planner` remain untouched.

### User Story 4 — Golden registration remains reusable and unchanged (Priority: P1)

`nib/provider.ModelProviderBlock`, `nib/mcp/spec.ServerBlock`, `nib/tool/spec.GoToolBlock` and
`nib/tool/spec.ExternalToolBlock` can be registered directly with `golden` by `r42` and carry no
sofa-specific block dependency.

**Acceptance**: the moved suites that register and decode these blocks pass; HCL block/attribute
tags, deterministic IDs and validation error text are unchanged.

## Functional Requirements

- **FR-001**: `nib/config` MUST expose `NewBaseConfig` and `LoadDirectoryContext` with their current
  signatures and sofa defaults, plus brand-aware variants that accept `brand.Config`.
- **FR-002**: Brand-aware configuration MUST derive the HCL config suffix from `brand.AppName`,
  the `golden` DSL names from `AppName` / `EnvVarPrefix`, and preserve caller-supplied DSL names.
- **FR-003**: `nib/module`, `nib/variableschema`, `nib/provider`, `nib/mcp`, `nib/mcp/spec`,
  `nib/tool/gotool` and `nib/tool/spec` MUST contain the moved implementations and tests with only
  import-path adjustments.
- **FR-004**: `nib/variableschema`, `nib/provider` and `nib/tool/spec` MUST consume generic
  primitives from `nib/spec`, never `internal/spec`.
- **FR-005**: Each vacated `internal/` package MUST expose real type aliases and forwarding
  functions/constants for every exported symbol.
- **FR-006**: `nib/...` MUST NOT import any `sofa/internal/...`, `sofa/cmd/...` or `sofa/tools/...`
  package, including from tests.
- **FR-007**: The slice MUST NOT modify HCL field names, error text, `golden` registration
  semantics, `web/**`, `MergeActor` semantics, or any parallel-branch-owned area.

## Edge Cases

- A directory containing only non-sofa `*.r42.hcl` files MUST fail default
  `LoadDirectoryContext` with the existing `no .sofa.hcl files found` error.
- A brand-aware loader MUST ignore files for other products in the same directory.
- Whitespace-only `brand.Config` fields MUST normalize through `WithDefaults()` before use.
- Explicit non-empty `DslFullName` / `DslAbbreviation` supplied by a caller MUST win over brand
  derivation.
- `EnvVarPrefix` without the canonical `<ABBREVIATION>_VAR_` shape MUST fall back to `AppName`.

## Success Criteria

- `go test ./nib/config/... ./nib/module/... ./nib/variableschema/... ./nib/provider/...
  ./nib/mcp/... ./nib/tool/gotool/... ./nib/tool/spec/... -count=1` passes.
- `go run ./cmd/nibboundary ./nib/...` exits 0.
- `go run ./scripts/check-go-quality.go` passes end to end.
- No diff under `web/**`, `internal/daprhost/**`, `internal/actor/**`, `internal/actorrt/**`,
  `internal/actorspec/**`, `internal/specgen/**`, `internal/artifact/**` or
  `internal/checkpoint/**`.
