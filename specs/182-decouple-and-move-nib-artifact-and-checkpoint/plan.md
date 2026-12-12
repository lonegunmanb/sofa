# Implementation Plan: Slice 182 — `nib/artifact` and Generic `nib/checkpoint`

**Feature Branch**: `182-decouple-and-move-nib-artifact-and-checkpoint`

**Created**: 2026-12-12

**Status**: Implemented

## Constitution Check

- **I. Spec-First Delivery**: This plan, `spec.md`, and `tasks.md` exist before closure; tasks are
  fully checked with verification evidence in `/.sofa/artifacts/summary.md`. PASS.
- **II. TDD**: New `nib/artifact` and `nib/checkpoint` tests pin paths, alias identity,
  `cty.Value` JSON round-trips, cross-machine publish/stage behavior, frozen checkpoint JSON keys,
  deep cloning, and snapshot round-trips. Existing artifact/checkpoint suites remain the behavioral
  safety net. PASS.
- **III. Pure Core & Real-Dependency Boundaries**: Portable declarations/envelopes are pure Go plus
  BlobStore interfaces; Git and Dapr coupling stays in `internal/checkpoint`. PASS.
- **IV. Runtime Enforcement Over Prompt Trust**: archive extraction keeps `os.OpenRoot`, symlink
  rejection, bounded readers, and SHA-256 verification unchanged. PASS.
- **V. Single-Node & Distributed Parity**: the same artifact service and portable record are used by
  local and distributed paths; only the Git extension remains sofa-specific. PASS.
- **VI. Research-First & Surgical Sizing**: one slice covers artifact extraction and checkpoint
  envelope split only; forbidden parallel-owner packages are untouched. PASS.

## Technical Context

- Go module: `github.com/lonegunmanb/sofa`.
- New public packages: `nib/artifact`, `nib/checkpoint`.
- Existing facades: `internal/artifact`, `internal/worker/spec`, `internal/checkpoint`,
  `internal/session.DiaryInput`.
- Safety net: existing `internal/artifact/artifact_test.go`, `internal/checkpoint/*_test.go`,
  `internal/worker/spec` JSON tests, plus new `nib/*` package tests.

## Design Decisions

1. **Artifact specs are the canonical leaf types.** `ArtifactSpec` is the primary name;
   `Artifact = ArtifactSpec` is a real alias for historical callers. HCL decoding remains in
   `internal/worker/spec` because it depends on `golden` helpers and `internal/sandbox/spec`.
2. **Service implementation moves wholesale.** `nib/artifact` imports only `nib/blob`, `nib/spec`,
   standard library, and third-party leaves. No `internal/git` or `internal/worker/spec` edge remains.
3. **Import JSON codec moves with the type.** The `cty.Value` wire representation moves to
   `nib/artifact/json.go`; the generic helper is duplicated locally to avoid an upward import.
4. **Diary type is part of the portable envelope.** `DiaryInput` moves to `nib/checkpoint`; the
   sofa session package keeps `type DiaryInput = nibcheckpoint.DiaryInput` so existing callers and
   JSON tags are unchanged. The rest of `internal/session` remains for slice 184.
5. **Checkpoint split follows the Git seam.** `CheckpointRecord`/status/errors/clones and
   `SnapshotStore` are generic; `NodeStateStore`, `LocalNodeStateStore`, `Manager`, ledger
   registration, commit/push, branch fences, and recovery remain in `internal/checkpoint`.
6. **Facades use real aliases only.** No `type X nibpkg.X` definitions were introduced.

## Blast Radius & Verification

- High blast radius: exported artifact service types and checkpoint record types.
- Mitigation: all existing tests remain compiled against the `internal` facades; package identity is
  preserved by aliases; targeted tests run before the full gate.
- Structural tooling: `go list`/`go build` used to detect import cycles; `gopls references` used to
  audit moved export call sites; no symbol renames were required.

## Forbidden Areas

No changes were made to `internal/daprhost`, `internal/actor/**`, `internal/actorrt`,
`internal/actorspec`, `internal/specgen`, `internal/sandbox/**`, `internal/harness/**`,
`internal/tool/**`, `internal/plan/**`, `web/**`, `verification/**`, or `MergeActor` semantics.

## Verification Commands

```bash
go test ./nib/artifact ./nib/checkpoint ./internal/artifact ./internal/checkpoint ./internal/worker/spec ./internal/session -count=1
go run ./cmd/nibboundary ./nib/...
go run ./scripts/check-go-quality.go
```
