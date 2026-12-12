# Feature Specification: `nib/brand` Product Prefixes + L0 Leaf Packages (`protocol` / `redact` / `blob`)

**Feature Branch**: `175-nib-brand-protocol-redact-blob`

**Created**: 2026-12-11

**Status**: Approved

**Input**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md` (§4.1, §5),
`docs/stage12/175-nib-brand-protocol-redact-blob.md`, `scripts/check-go-quality.go`,
`tools/linters/nibboundary/analyzer.go`.

## Scope

Slice 175 is the **first** Stage 12 slice that puts real code into the top-level `nib/` module tree.
It is a pure structural extraction: it creates the product-prefix configuration package `nib/brand`
and relocates three dependency-free L0 packages into `nib/`:

- `internal/protocol` → `nib/protocol`
- `internal/redact` → `nib/redact`
- `internal/blob` (with `presigned` and `s3`) → `nib/blob` (with `presigned` and `s3`)

Every original `internal/` package keeps a **real Go type alias** facade
(`type X = nibpkg.X`) plus constant/variable/function forwarding, so all existing callers compile
unchanged and behavior is byte-for-byte identical. Slice 191 deletes these facades and migrates the
call sites.

It does **not** change business logic, error codes, digest verification, redaction algorithms, CLI
output, REST/WebSocket JSON, `.sofaplan` semantics, MCP tool contracts, TLA+ contracts, or any UI
code.

## Definitions

- **nib**: the domain-agnostic distributed-DAG substrate at `github.com/lonegunmanb/sofa/nib/...`.
  It must never import `sofa/internal/...`, `sofa/cmd/...`, or `sofa/tools/...` (`[NIB001]`).
- **Real type alias**: `type X = nibpkg.X` — an identity alias, never a defined type
  (`type X nibpkg.X`), so method sets, interface satisfaction, and struct literals are preserved.
- **Facade package**: an `internal/...` package that only re-exports nib symbols.

## User Scenarios & Testing

### User Story 1 — Product prefixes are a frozen, reusable configuration value (Priority: P1)

A nib substrate package needs to name a Dapr component, a topic, an environment-variable prefix, a
plan extension, an MCP tool prefix, and the in-container state directory without hard-coding the
`sofa` product name. `nib/brand` supplies that table, and `brand.DefaultSofa()` reproduces today's
literals exactly so sofa's wire surface does not move.

**Acceptance**: `brand.DefaultSofa()` returns `AppName = "sofa"`, `PubSubName = "sofa-pubsub"`,
`EventTopicPrefix = "sofa"`, `EnvVarPrefix = "SOFA_VAR_"`, `PlanExtension = ".sofaplan"`,
`ToolPrefix = "sofa_"`, `ContainerRootDir = "/.sofa"`; `Config.WithDefaults()` fills every blank or
whitespace-only field with those defaults and preserves non-blank overrides.

### User Story 2 — Callers keep compiling against `internal/*` (Priority: P1)

Existing sofa packages (`internal/actor/**`, `internal/worker/**`, `internal/cli/**`,
`internal/server/**`, `internal/mcpserver/**`, `internal/daprhost/**`, `internal/sandbox/**`, …)
continue to import `internal/protocol`, `internal/redact`, `internal/blob`,
`internal/blob/presigned`, and `internal/blob/s3` with zero source changes.

**Acceptance**: `go build ./...` and `go vet ./...` pass with no edits outside the facade packages.

### User Story 3 — The nib boundary gate runs green for the first time (Priority: P1)

`scripts/check-go-quality.go` now detects a populated `nib/` tree and therefore executes
`go run ./cmd/nibboundary ./nib/...`. The L0 packages must be genuinely domain-agnostic.

**Acceptance**: `nibboundary ./nib/...` reports no `[NIB001]` findings, and the full gate
(`gofmt`, `go vet ./...`, `nibboundary`, `go test ./... -count=1 -p 1`) passes.

## Functional Requirements

- **FR-001**: `nib/brand` MUST expose a `Config` struct with the seven frozen fields `AppName`,
  `PubSubName`, `EventTopicPrefix`, `EnvVarPrefix`, `PlanExtension`, `ToolPrefix`,
  `ContainerRootDir`.
- **FR-002**: `nib/brand.DefaultSofa()` MUST return the exact literals listed in User Story 1, each
  as a fresh value (no shared mutable state).
- **FR-003**: `Config.WithDefaults()` MUST return a copy where every blank/whitespace-only field is
  replaced by the `DefaultSofa()` value and every non-blank field is preserved verbatim.
- **FR-004**: `nib/protocol` MUST contain the moved transition tables, handoff DTOs, step-context and
  backoff helpers with unchanged package name (`protocol`) and unchanged exported API.
- **FR-005**: `nib/redact` MUST contain the moved streaming redactor with unchanged behavior,
  `Placeholder`, and exported API.
- **FR-006**: `nib/blob`, `nib/blob/presigned`, and `nib/blob/s3` MUST contain the moved stores with
  unchanged SHA-256 verification, fail-closed zero-credential contract, and exported API; their
  internal imports MUST point at `nib/blob`.
- **FR-007**: `internal/protocol`, `internal/redact`, `internal/blob`, `internal/blob/presigned`, and
  `internal/blob/s3` MUST remain compilable facades built exclusively from real type aliases plus
  const/var/function forwarding.
- **FR-008**: No package under `nib/` (including `_test` files) may import `sofa/internal/...`,
  `sofa/cmd/...`, or `sofa/tools/...`.
- **FR-009**: `web/**`, `MergeActor` business semantics, `daprhost`, `actor*`, `sandbox`, and
  `harness` MUST be untouched.
- **FR-010**: Every test that previously pinned behavior in `internal/{protocol,redact,blob,
  blob/presigned,blob/s3}` MUST move with its implementation so coverage is preserved.

## Success Criteria

- **SC-001**: `go build ./...`, `go vet ./...`, and `go test ./... -count=1 -p 1` pass.
- **SC-002**: `go run ./cmd/nibboundary ./nib/...` exits 0 with no `[NIB001]` findings.
- **SC-003**: `go run ./scripts/check-go-quality.go` passes end to end.
- **SC-004**: `nib/brand` literal assertions pass for all seven fields.
- **SC-005**: `git diff --stat` shows zero changes under `web/`, `verification/`, `internal/actor/`,
  `internal/daprhost/`, `internal/sandbox/`, and `internal/harness*` implementation files.

## Out of Scope

- Call-site migration away from `internal/*` facades (slice 191).
- `nib/daprhost`, `nib/actor*`, `nib/sandbox`, `nib/harness*` extractions (later Stage 12 slices).
- Any behavioral fix, performance change, or wire-format change.
