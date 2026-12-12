# Feature Specification: Sandbox declaration, Harness plugin installer and immutable Plan archive

**Feature Branch**: `179-nib-sandbox-spec-harness-installer-and-plan`

**Created**: 2026-12-12

**Status**: Approved

**Input**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md`,
`docs/stage12/179-nib-sandbox-spec-harness-installer-and-plan.md`,
`.specify/memory/constitution.md`, `scripts/check-go-quality.go`,
`tools/linters/nibboundary/analyzer.go`.

## Scope

Slice 179 is a pure structural extraction of the L1 multi-runtime sandbox declaration layer, the
multi-harness plugin declaration/installation layer and the immutable plan archive format into the
top-level `nib` substrate:

- `internal/sandbox/spec` -> `nib/sandbox/spec`
- `internal/harness/spec` -> `nib/harness/spec`
- `internal/harness` -> `nib/harness`
- `internal/harness/installer` -> `nib/harness/installer`
- `internal/plan` -> `nib/plan`

Every vacated `internal/` package keeps a **real Go type alias** facade (`type X = nibpkg.X`) plus
constant/function/variable forwarding, so all existing sofa callers compile unchanged and behavior is
byte-for-byte identical. Slice 191 deletes these facades.

`internal/sandbox/runtime` is explicitly out of scope: the blueprint requires slice 180 to decouple
it from `internal/git` and `internal/worker/spec` before it can move. The slice does not change HCL
block names, attribute names, decoding rules, validation messages, task scheduling constraint
allow-lists, `.sofaplan` JSON keys, `bundle_sha256` permission normalization, `plugins.lock.json`
signature verification, CLI output, REST/WS JSON, MCP contracts, TLA+ contracts or `web/**`.

## Definitions

- **nib**: the domain-agnostic distributed-DAG substrate at
  `github.com/lonegunmanb/sofa/nib/...`. It must never import `sofa/internal/...`,
  `sofa/cmd/...`, or `sofa/tools/...` (`[NIB001]`).
- **Real type alias**: `type X = nibpkg.X`; never a defined type (`type X nibpkg.X`).
- **Facade package**: an `internal/...` package that only re-exports nib symbols.
- **Brand-aware archive**: the plan archive naming/metadata driven by a `nib/brand.Config`
  (`AppName`, `PlanExtension`, `ContainerRootDir`) with `brand.DefaultSofa()` reproducing the
  current literals exactly.
- **Brand-aware plugin discovery**: local harness plugin directory discovery, cache root, binary
  name and container mount path driven by `nib/brand.Config` with sofa defaults.

## User Scenarios & Testing

### User Story 1 — Sandbox declarations are reusable outside sofa (Priority: P1)

A downstream engine such as `r42` can decode and validate the multi-runtime `sandbox` block
(`podman` / `docker` / `nerdctl` / `katacontainer` / `gvisor` / `host`, nested container engines,
devices, mounts, affinities, constraints and mount budgets) without importing `sofa/internal`.

**Acceptance**: `nib/sandbox/spec` compiles, its moved suite passes and it maps scheduling specs
onto `nib/sched` types without importing `internal/third_party/wontonsched`.

### User Story 2 — Harness declaration and installer are reusable outside sofa (Priority: P1)

A downstream engine can decode `harness "<name>"` blocks, read/validate `plugins.lock.json`, resolve
local development plugins and download/verify GitHub Release plugin archives without importing
`sofa/internal`.

**Acceptance**: `nib/harness/spec`, `nib/harness` and `nib/harness/installer` compile, their moved
suites pass and no `nib/harness...` package imports `sofa/internal`.

### User Story 3 — Plan archive format is reusable and brand-parameterized (Priority: P1)

A downstream engine can encode, decode, display and archive its plans with the same immutable
`plan.json` schema and self-contained ZIP layout, while naming its own `.r42plan` / `.r42.hcl` /
`.r42vars` artifacts through `brand.Config`.

**Acceptance**: `SaveArchive`/`LoadArchive` round-trip byte-deterministically; a zero-value
`brand.Config` (or `brand.DefaultSofa()`) reproduces `.sofaplan` / `sofa` manifest DSL /
`.sofa.hcl` / `.sofavars` / `.sofa` behavior exactly; an `r42` brand writes `sofa_dsl: "r42"` under
the unchanged JSON key and honors `.r42plan`, `.r42.hcl`, `.r42vars` and `.r42`.

### User Story 4 — Harness plugin discovery is brand-parameterized (Priority: P1)

A downstream engine can discover `<state>/plugins` and `~/.<app>/plugins` local harness plugins,
honor `<APP>_PLUGIN_DIR`, cache downloaded plugins under `~/.<app>/cache/plugins`, look for
`<app>-harness-<name>` binaries and mount them at `/<app-root>/harness/`.

**Acceptance**: zero-value `ResolveOptions.Brand` keeps `SOFA_PLUGIN_DIR`, `.sofa/plugins`,
`~/.sofa/cache/plugins`, `sofa-harness-<name>` and `/.sofa/harness/` identical; an `r42` brand
uses `R42_PLUGIN_DIR`, `.r42/plugins`, `~/.r42/cache/plugins`, `r42-harness-<name>` and
`/.r42/harness/`.

### User Story 5 — Existing sofa call sites keep compiling (Priority: P1)

Every sofa package importing `internal/sandbox/spec`, `internal/harness/spec`, `internal/harness`,
`internal/harness/installer` or `internal/plan` continues to compile with zero source edits and
identical behavior.

**Acceptance**: `go build ./...` succeeds with no call-site edits outside the moved packages and
their facades; the facades expose every exported symbol with real aliases/forwards.

## Functional Requirements

- **FR-001**: `nib/sandbox/spec` MUST contain the moved implementation and tests with only the
  `internal/third_party/wontonsched` -> `nib/sched` import rewrite; all sandbox runtime values,
  constraint operators, mount budgets and Kata Windows mount checks MUST be unchanged.
- **FR-002**: `nib/harness/spec` MUST contain the moved `harness` block, configuration snapshot and
  JSON codec with only import-path adjustments.
- **FR-003**: `nib/harness` MUST contain the moved plugin lock files, signature/attestation
  verification and GitHub Release fetcher with only `internal/config` -> `nib/config`,
  `internal/harness/spec` -> `nib/harness/spec` and `internal/module` -> `nib/module` rewrites.
- **FR-004**: `nib/harness/installer` MUST contain the moved installer and MUST accept
  `ResolveOptions.Brand brand.Config`; `AppName` and `ContainerRootDir` MUST drive the local plugin
  directory, `<APP>_PLUGIN_DIR`, cache root, binary name and container mount path. Zero value MUST
  behave as `brand.DefaultSofa()`.
- **FR-005**: `nib/plan` MUST contain the moved plan model, JSON codec, display, skills normalizer,
  archive reader/writer and permission helpers with only import-path rewrites plus
  `ArchiveSource.Brand` / `LoadArchiveOptions.Brand`.
- **FR-006**: `nib/plan` brand derivation MUST only affect naming/metadata: the manifest JSON key
  stays `sofa_dsl`, archive entry names stay `manifest.json` / `plan.json` /
  `plugins.lock.json`, `bundle_sha256` normalization (0644/0755) is untouched and load-time
  integrity checks stay identical.
- **FR-007**: Each vacated `internal/` package MUST expose real type aliases and forwarding
  functions/constants/variables for every exported symbol.
- **FR-008**: `nib/...` MUST NOT import any `sofa/internal/...`, `sofa/cmd/...` or `sofa/tools/...`
  package, including from tests.
- **FR-009**: The slice MUST NOT modify `web/**`, `MergeActor` semantics, `internal/sandbox/runtime`,
  `internal/daprhost`, `internal/actor/**`, `internal/actorrt`, `internal/actorspec`,
  `internal/specgen`, `internal/artifact` or `internal/checkpoint`.

## Edge Cases

- A zero-value `brand.Config` passed to `SaveArchive`, `LoadArchive` or `ResolveOptions` MUST
  normalize through `WithDefaults()`; it MUST NOT yield empty names.
- Loading a `sofa` archive with an `r42` brand MUST fail with the existing
  `unsupported archive sofa_dsl` error shape, proving the brand fences product archives.
- `.sofavars.json` and `.sofavars` MUST both be excluded from bundles; the brand equivalent MUST
  exclude `.<app>vars` and `.<app>vars.json`.
- A whitespace/`/`-wrapped `ContainerRootDir` MUST normalize to the bare directory name used by
  archive and plugin directory discovery.
- `ArchiveSource.Brand` MUST NOT alter the deterministic byte output for `sofa`; two runs with
  `brand.DefaultSofa()` MUST still hash identically.

## Success Criteria

- `go test ./nib/sandbox/spec/... ./nib/harness/spec/... ./nib/harness/... ./nib/harness/installer/...
  ./nib/plan/... -count=1` passes.
- `go test ./internal/sandbox/spec/... ./internal/harness/... ./internal/plan/... -count=1` passes
  through the facades.
- `go run ./cmd/nibboundary ./nib/...` exits 0.
- `go run ./scripts/check-go-quality.go` passes end to end.
- No diff under `web/**`, `internal/daprhost/**`, `internal/actor/**`, `internal/actorrt/**`,
  `internal/actorspec/**`, `internal/specgen/**`, `internal/artifact/**`,
  `internal/checkpoint/**` or `internal/sandbox/runtime/**`.
