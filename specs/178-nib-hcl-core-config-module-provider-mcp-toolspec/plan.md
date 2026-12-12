# Implementation Plan: Domain-agnostic HCL core extraction

**Branch**: `178-nib-hcl-core-config-module-provider-mcp-toolspec` | **Date**: 2026-12-12 |
**Spec**: `specs/178-nib-hcl-core-config-module-provider-mcp-toolspec/spec.md`

## Summary

Move the shared HCL foundation into `nib/` as a structural-only refactor. Implementations and
tests move verbatim apart from import paths; `internal/` keeps real type aliases and forwarding
functions for gradual repair. `nib/config` gains a brand-aware surface while its legacy sofa
surface keeps the exact `brand.DefaultSofa()` behavior.

## Technical Context

**Language/Version**: Go 1.27.3

**Primary Dependencies**: `hashicorp/hcl/v2`, `github.com/lonegunmanb/golden`,
`github.com/lonegunmanb/hclfuncs`, `github.com/hashicorp/go-getter/v2`,
`github.com/zclconf/go-cty`, `github.com/lonegunmanb/go-defaults`.

**Storage**: N/A (pure HCL parsing / validation / planning blocks).

**Testing**: Tier 1 `go test ./... -count=1 -p 1`; package-level tests moved with each package;
`nibboundary` dependency-direction lint.

**Target Platform**: Cross-platform Go (Linux/macOS/Windows; existing build tags untouched).

**Project Type**: Single Go module (`github.com/lonegunmanb/sofa`) with a public `nib` subtree.

**Performance Goals**: No behavioral or performance change; parsing and decoding code is moved
without modifying algorithms.

**Constraints**: `[NIB001]` one-way dependency; structural-before-behavioral; real aliases only;
no parallel-branch areas touched; no `web/**` changes.

**Scale/Scope**: 8 source packages, their tests, and 8 alias facades.

## Constitution Check

*GATE: Passed before implementation.*

- **I. Spec-First Delivery**: `spec.md`, `plan.md`, and `tasks.md` exist for slice 178.
- **II. Strict TDD**: Package moves carry their existing tests; new brand-aware config behavior is
  covered by new failing-first tests before implementation.
- **III. Pure Core & Real-Dependency Boundaries**: The moved packages are pure HCL/AST/validation
  code with no daemon, container, or Git dependency.
- **IV. Runtime Enforcement Over Prompt Trust**: No runtime safety semantics changed.
- **V. Single-Node & Distributed Parity**: No control-plane or execution behavior changed.
- **VI. Research-First & Surgical Task Sizing**: Dependencies were audited with `go list`; only
  zero-`internal`-leak packages were moved; `internal/module/spec` and `internal/planner` were
  excluded.

## Project Structure

### Documentation

```text
specs/178-nib-hcl-core-config-module-provider-mcp-toolspec/
├── spec.md
├── plan.md
└── tasks.md
```

### Source Code

```text
nib/
├── config/          # golden base config, HCL directory loader, functions
├── module/          # recursive local/remote module installer
├── variableschema/  # root variable schema inspection + JSON/text rendering
├── provider/        # model_provider block + retry/header validation
├── mcp/             # mcp_server config value objects
├── mcp/spec/        # mcp_server HCL block
└── tool/
    ├── gotool/      # offline inline Go tool AST analysis
    └── spec/        # go_tool / external_tool HCL blocks + constraints
internal/
├── config/          # compatibility facade
├── module/          # compatibility facade; module/spec untouched
├── variableschema/  # compatibility facade
├── provider/        # compatibility facade
├── mcp/             # compatibility facade
├── mcp/spec/        # compatibility facade
└── tool/
    ├── gotool/      # compatibility facade
    └── spec/        # compatibility facade
```

## Phase Plan

1. **Red** — Move/copy the existing package tests first and add brand-aware config tests that pin
   `r42` suffix/DSL/env-prefix behavior and sofa backward compatibility.
2. **Green: config** — Implement `nib/config` with `brand.DefaultSofa()` wrappers and
   `*WithBrand` variants.
3. **Green: other packages** — Move implementation files, rewrite only internal import paths to
   `nib/...`, and run each moved package suite.
4. **Facades** — Replace every vacated `internal/` package with real aliases and forwarding
   functions/constants for all exported symbols.
5. **Verify** — `gofmt`, `go build ./...`, `go vet ./...`, `nibboundary ./nib/...`, targeted tests,
   then `go run ./scripts/check-go-quality.go`.
6. **Document** — Write `/.sofa/artifacts/summary.md`.

## Research Decisions

- **Config suffix source**: `brand.Config` has no dedicated HCL suffix field (frozen in slice 175),
  so the loader derives `"." + AppName + ".hcl"`. `sofa` remains `.sofa.hcl`; `r42` yields
  `.r42.hcl`.
- **Environment prefix mapping**: `golden` reads `<UPPER(abbreviation)>_VAR_<name>`. The brand-aware
  constructor derives the abbreviation from the canonical `EnvVarPrefix` shape
  (`SOFA_VAR_` -> `sofa`, `R42_VAR_` -> `r42`) and falls back to `AppName` otherwise.
- **Explicit DSL names win**: Callers that already pass `DslFullName` / `DslAbbreviation` are never
  overridden, preserving existing sofa call sites.
- **Tool `spec` block names**: `nib/tool/spec` keeps the package name `spec`; its HCL tags and
  exported type names are unchanged.
- **No `internal/module/spec` move**: It imports `internal/worker/spec`, which is explicitly
  forbidden by the blueprint.

## Complexity Tracking

No constitution violations or complexity exceptions.
