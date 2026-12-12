# Feature Specification: Decouple and Move `nib/artifact` and Generic `nib/checkpoint`

**Feature Branch**: `182-decouple-and-move-nib-artifact-and-checkpoint`

**Created**: 2026-12-12

**Status**: Approved

**Input**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md` (§3, §5),
`docs/stage12/182-decouple-and-move-nib-artifact-and-checkpoint.md`,
`scripts/check-go-quality.go`, `tools/linters/nibboundary/analyzer.go`.

## Scope

Slice 182 is a pure structural extraction. It moves the domain-neutral artifact declarations,
packing, digest verification, publication, import staging, and BlobStore snapshot/restore into
top-level `nib/artifact`. It also splits checkpointing into:

- `nib/checkpoint`: the portable checkpoint envelope (`CheckpointRecord` / `CheckpointEnvelope`),
  `Seq`, `TimelineSeq`, status/error sentinels, diary payload, deep-clone helpers, and a BlobStore
  snapshot facade;
- `internal/checkpoint`: the sofa Git extension that keeps ledger registration, epoch fencing,
  commit/push, remote-branch alignment, and cross-machine recovery orchestration.

Existing `internal` call sites keep compiling through **real type aliases** and thin forwarding.
Slice 191 removes the temporary facades.

This slice does not modify `web/**`, `MergeActor`, checkpoint JSON field names, Git checkout
semantics, Dapr State compatibility, CLI output, REST/WS JSON, `.sofaplan`, MCP contracts, or TLA+
contracts.

## Definitions

- **nib**: the domain-agnostic distributed-DAG substrate at `github.com/lonegunmanb/sofa/nib/...`.
- **Real type alias**: `type X = nibpkg.X`, never `type X nibpkg.X`.
- **Portable envelope**: checkpoint metadata whose representation does not depend on Git, sofa
  branch naming, repositories, or the sofa domain.
- **Git extension**: the `internal/checkpoint` orchestration that combines the portable envelope
  with `internal/git` and the Run branch ledger.

## User Scenarios & Testing

### User Story 1 — Portable artifact declarations and transfer (Priority: P1)

An AI workflow substrate can declare file/directory artifacts and imports without importing sofa's
worker schema or Git packages. `nib/artifact` publishes deterministic content-addressed ZIP
artifacts, verifies digests, safely stages imports across machines, and validates declared artifacts
without symlink or path escape.

**Acceptance**: artifact declarations expose container/host paths and import sub-paths from
`nib/artifact`; a local BlobStore publish on machine A followed by staging on machine B restores the
exact bytes after machine A is deleted; `Validate` returns the existing `artifact_missing` issue for
a required missing file.

### User Story 2 — Existing sofa artifact call sites remain source-compatible (Priority: P1)

Existing packages that import `internal/artifact` and `internal/worker/spec` continue to compile and
behave unchanged.

**Acceptance**: `internal/artifact` is a facade of aliases/forwards; `internal/worker/spec.Artifact`
and `ImportArtifact` are real aliases to `nib/artifact`; the existing artifact and checkpoint suites
pass without call-site rewrites.

### User Story 3 — Portable checkpoint envelope with unchanged JSON (Priority: P1)

The substrate stores checkpoint metadata, diary context, timeline sequence, status, and BlobStore
snapshot references using a domain-neutral envelope. Sofa keeps Git-specific epoch/branch logic on
top.

**Acceptance**: `CheckpointRecord` marshals the same frozen JSON keys (`seq`, `timeline_seq`,
`epoch`, `branch`, `base_sha`, `initial_sha`, `final_sha`, `artifacts_snapshot`, `diary`, `status`);
`nib/checkpoint.SnapshotStore` saves and restores a staging directory through BlobStore; the existing
two-phase Git checkpoint/recovery suite passes.

### User Story 4 — The nib boundary remains clean (Priority: P1)

`nib/artifact` and `nib/checkpoint` (including tests) must not import `sofa/internal/...`,
`sofa/cmd/...`, or `sofa/tools/...`.

**Acceptance**: `go run ./cmd/nibboundary ./nib/...` exits 0 with no `[NIB001]` finding, and
`go run ./scripts/check-go-quality.go` passes end to end.

## Functional Requirements

- **FR-001**: `nib/artifact` MUST define `ArtifactSpec`/`ImportSpec` plus historical aliases
  `Artifact`/`ImportArtifact`, the four artifact/import root constants, path helpers,
  `ValidateSafeLabel`, and `EffectiveImportRelPath`.
- **FR-002**: `nib/artifact` MUST own the complete `Service` implementation (`Publish`,
  `StageImports`, `SnapshotStagingDir`, `RestoreStagingDir`), archive safety limits, digest
  verification, local cache locking, and permission restrictions.
- **FR-003**: `nib/artifact` MUST own `Validate` and the structured issue codes without importing
  sofa `internal/`.
- **FR-004**: `ImportSpec` JSON round-trips MUST preserve `cty.Value` `Sources` using the exact
  existing wire representation.
- **FR-005**: `internal/artifact` facade APIs MUST use real aliases/forwards and keep all existing
  callers compiling.
- **FR-006**: `internal/worker/spec` MUST alias `Artifact`/`ArtifactSpec` and
  `ImportArtifact`/`ImportSpec` to `nib/artifact`, while retaining HCL decoding in `internal`.
- **FR-007**: `nib/checkpoint` MUST define `Status`, `StatusPending`, `StatusComplete`,
  `ErrStaleEpoch`, `ErrNoAlignedCheckpoint`, `DiaryInput`, `CheckpointRecord`,
  `CheckpointEnvelope`, `Clone`, clone helpers, and `SnapshotStore`.
- **FR-008**: checkpoint JSON field names and tags MUST remain byte-compatible; moving
  `DiaryInput` MUST keep `internal/session.DiaryInput` a real alias so existing struct literals and
  methods keep working.
- **FR-009**: `internal/checkpoint` MUST retain Git ledger registration, epoch fencing, commit/push,
  remote alignment, recovery branch fencing, and `FormatDiaryPromptContext`; it MUST compose
  `nib/checkpoint` types and snapshots.
- **FR-010**: No file under the parallel-owner forbidden areas may be modified:
  `internal/daprhost`, `internal/actor/**`, `internal/actorrt`, `internal/actorspec`,
  `internal/specgen`, `internal/sandbox/**`, `internal/harness/**`, `internal/tool/**`,
  `internal/plan/**`.

## Non-Functional Requirements

- **NFR-001**: Zero behavior change for artifact ZIP layout, SHA-256 values, cache healing, import
  path overlap checks, checkpoint sequencing, epoch fencing, recovery alignment, and error strings.
- **NFR-002**: `go test ./internal/artifact ./internal/checkpoint ./internal/worker/spec ./nib/...`
  passes with `-count=1`.
- **NFR-003**: `gofmt`, `go vet ./...`, `nibboundary ./nib/...`, and
  `go run ./scripts/check-go-quality.go` pass.

## Key Entities

- `nib/artifact.ArtifactSpec` / `ImportSpec` — portable declarations.
- `nib/artifact.Service` — content-addressed ZIP publication/import staging.
- `nib/artifact.PublishedArtifact` / `ImportRequest` / `ImportSource` — cross-machine transfer DTOs.
- `nib/checkpoint.CheckpointRecord` / `CheckpointEnvelope` — portable checkpoint envelope.
- `nib/checkpoint.SnapshotStore` — BlobStore non-Git snapshot facade.
- `internal/checkpoint.Manager` / `LocalNodeStateStore` — sofa Git checkpoint extension.

## Success Criteria

- SC-001: Existing artifact and checkpoint tests pass unchanged.
- SC-002: `nib/...` imports no sofa `internal/`, `cmd/`, or `tools/` package.
- SC-003: The full repository quality command passes before completion.
- SC-004: No forbidden-area file or `web/**` file changes.
