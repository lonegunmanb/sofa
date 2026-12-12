# Implementation Plan: Sandbox declaration, Harness installer and Plan archive extraction

**Branch**: `179-nib-sandbox-spec-harness-installer-and-plan` | **Date**: 2026-12-12 |
**Spec**: `specs/179-nib-sandbox-spec-harness-installer-and-plan/spec.md`

## Summary

Move the L1 sandbox declaration, harness declaration/installer and immutable plan archive packages
into `nib/` as a structural-only refactor. Implementations and tests move verbatim apart from import
paths; `internal/` keeps real type aliases and forwarding functions for gradual repair.
`nib/harness/installer` and `nib/plan` gain additive `brand.Config` fields whose zero value
reproduces current sofa literals exactly.

## Technical Context

**Language/Version**: Go 1.27.3

**Primary Dependencies**: `hashicorp/hcl/v2`, `github.com/lonegunmanb/golden`,
`github.com/ProtonMail/go-crypto/openpgp`, `github.com/zclconf/go-cty`, `archive/zip`,
`crypto/sha256`.

**Storage**: Filesystem (plan archives, `plugins.lock.json`, local plugin bundles, plugin cache);
no database.

**Testing**: Tier 1 `go test ./... -count=1 -p 1`; package-level tests moved with each package;
`nibboundary` dependency-direction lint.

**Target Platform**: Cross-platform Go (Linux/macOS/Windows; existing `permissions_unix.go` /
`permissions_windows.go` build tags move unchanged).

**Project Type**: Single Go module (`github.com/lonegunmanb/sofa`) with a public `nib` subtree.

**Performance Goals**: No behavioral or performance change; archive ZIP assembly, SHA-256
normalization and plugin extraction are moved without modifying algorithms.

**Constraints**: `[NIB001]` one-way dependency; structural-before-behavioral; real aliases only;
no parallel-branch areas touched; no `web/**` changes; no `.sofaplan` JSON key, permission or
signature-verification changes.

**Scale/Scope**: 5 source packages, their tests, 5 alias facades and 2 additive brand surfaces.

## Constitution Check

*GATE: Passed before implementation.*

- **I. Spec-First Delivery**: `spec.md`, `plan.md`, and `tasks.md` exist for slice 179.
- **II. Strict TDD**: Package moves carry their existing tests; the new brand-aware archive and
  plugin-discovery behavior is covered by failing-first tests before implementation.
- **III. Pure Core & Real-Dependency Boundaries**: The moved packages are pure declaration,
  archive and plugin-installation code; `nib/` imports only `nib/` and `pkg/` leaves.
- **IV. Runtime Enforcement Over Prompt Trust**: No runtime safety semantics changed.
- **V. Single-Node & Distributed Parity**: No control-plane or execution behavior changed.
- **VI. Research-First & Surgical Task Sizing**: Dependencies were audited with `go list`; only
  packages with zero `internal` leaks were moved; `internal/sandbox/runtime` stays for slice 180.

## Project Structure

### Documentation

```text
specs/179-nib-sandbox-spec-harness-installer-and-plan/
├── spec.md
├── plan.md
└── tasks.md
```

### Source Code

```text
nib/
├── sandbox/
│   └── spec/          # sandbox block, drivers, devices, mounts, budgets, kata host mounts
├── harness/
│   ├── spec/          # harness "<name>" block + HarnessConfig + JSON codec
│   ├── lock.go        # plugins.lock.json schema, signature/attestation verification, fetcher
│   └── installer/     # local plugin discovery + verified remote plugin cache
└── plan/              # immutable Plan model, codec, display, skills, ZIP archive
internal/
├── sandbox/spec/      # compatibility facade; sandbox/runtime untouched (slice 180)
├── harness/spec/      # compatibility facade
├── harness/           # compatibility facade
├── harness/installer/ # compatibility facade
└── plan/              # compatibility facade
```

## Phase Plan

1. **Red** — Add brand-aware archive tests (r42 metadata + naming, sofa backward compatibility) and
   brand-aware plugin-discovery tests (r42 local dir/env/binary/container path, sofa defaults).
2. **Green: sandbox spec** — Move implementation and tests; rewrite
   `internal/third_party/wontonsched` -> `nib/sched`; run the moved suite.
3. **Green: harness spec / harness** — Move implementation and tests; rewrite `internal/config`,
   `internal/module` and `internal/harness/spec` imports to `nib/`; run the moved suites.
4. **Green: harness installer** — Move implementation and tests; add `ResolveOptions.Brand` and
   derive state dir, env var, binary name, cache root and container mount path from it.
5. **Green: plan** — Move implementation and tests; rewrite `internal/spec`, `internal/harness`,
   `internal/harness/spec` and `internal/module` imports; add `ArchiveSource.Brand` /
   `LoadArchiveOptions.Brand` and derive manifest DSL, config suffix, plan/vars suffixes and state
   directory skip from it.
6. **Facades** — Replace every vacated `internal/` package with real aliases and forwarding
   functions/constants/variables for all exported symbols.
7. **Verify** — `gofmt`, `go build ./...`, `go vet ./...`, `nibboundary ./nib/...`, targeted tests,
   then `go run ./scripts/check-go-quality.go`.
8. **Document** — Write `/.sofa/artifacts/summary.md`.

## Research Decisions

- **`nib/sched` over the facade**: `internal/sandbox/spec` imported
  `internal/third_party/wontonsched`, which is only a deprecated forwarding facade to `nib/sched`;
  `nib/sandbox/spec` imports `nib/sched` directly so `[NIB001]` stays green.
- **Additive brand fields, not new entry points**: `ResolveOptions.Brand` and
  `ArchiveSource.Brand` / `LoadArchiveOptions.Brand` keep every existing sofa call site compiling
  unchanged; zero values normalize through `brand.Config.WithDefaults()`.
- **Naming-only brand in plan**: `sofa_dsl` stays the JSON key; only its value is driven by
  `AppName`. `bundle_sha256`, entry names, byte budgets and load-time integrity checks are
  untouched. The config suffix is `.` + `AppName` + `.hcl`; vars suffixes are `.` + `AppName` +
  `vars` (+ `.json`); the skipped state directory is `ContainerRootDir` without slashes.
- **Brand in installer**: the local discovery bases (`<workdir>/<state>/plugins`,
  `~/.<state>/plugins`), `<APP>_PLUGIN_DIR`, cache root `~/.<state>/cache/plugins`, binary
  `<AppName>-harness-<name>` and container mount `<ContainerRootDir>/harness/` all derive from the
  brand; `brand.DefaultSofa()` reproduces today's literals.
- **`internal/sandbox/runtime` excluded**: it still imports `internal/git` and
  `internal/worker/spec`; the blueprint assigns its decoupling and move to slice 180.

## Complexity Tracking

No constitution violations or complexity exceptions.
