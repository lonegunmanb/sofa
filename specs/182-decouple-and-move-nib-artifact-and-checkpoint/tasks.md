# Tasks: Slice 182 — `nib/artifact` and Generic `nib/checkpoint`

## Phase 1 — Red: Characterization and Contract Tests

- [x] T001 Add `nib/artifact` tests pinning `ArtifactSpec`/`Artifact` identity, container/host paths,
      import path resolution, and safe-label rejection.
- [x] T002 Add `nib/artifact` JSON tests pinning `ImportSpec.Sources` `cty.Value` round-trip through
      the existing wire representation.
- [x] T003 Add `nib/artifact` service tests pinning deterministic publish, delete-machine-A import
      staging, byte equality, and `artifact_missing` validation issues.
- [x] T004 Add `nib/checkpoint` tests pinning frozen JSON keys (`seq`, `timeline_seq`, `epoch`,
      `branch`, `base_sha`, `initial_sha`, `final_sha`, `artifacts_snapshot`, `diary`, `status`).
- [x] T005 Add `nib/checkpoint` tests pinning deep clone isolation for diary slices and snapshot
      metadata, plus BlobStore snapshot save/restore.

## Phase 2 — Green: `nib/artifact`

- [x] T006 Create `nib/artifact/types.go` with `ArtifactSpec`, `ImportSpec`, historical real aliases
      `Artifact`/`ImportArtifact`, root constants, path helpers, `ValidateSafeLabel`, and
      `EffectiveImportRelPath`.
- [x] T007 Create `nib/artifact/json.go` preserving the exact `cty.Value` `Sources` JSON wire format.
- [x] T008 Move the full artifact `Service`, ZIP packing/unpacking, cache locking, digest checks,
      size/entry limits, and OS permission restrictions into `nib/artifact`.
- [x] T009 Move `Validate` and structured artifact issue construction into `nib/artifact`, importing
      `nib/spec` instead of `internal/spec`.
- [x] T010 Confirm `nib/artifact` imports no `sofa/internal/...`, `sofa/cmd/...`, or `sofa/tools/...`.

## Phase 3 — Facades for artifact callers

- [x] T011 Replace `internal/artifact` implementation files with `artifact_alias.go` containing real
      aliases plus `NewService`/`Validate` forwards.
- [x] T012 Replace `internal/worker/spec` artifact struct declarations with real aliases to
      `nib/artifact`; retain HCL decoding and cty-value construction in `internal`.
- [x] T013 Remove `ImportArtifact` methods from `internal/worker/spec/json_codec.go` now that the real
      type owns its JSON codec.

## Phase 4 — Green: Generic `nib/checkpoint`

- [x] T014 Create `nib/checkpoint/record.go` with `Status`, status constants, sentinel errors,
      `DiaryInput`, `CheckpointRecord`, `CheckpointEnvelope`, `Clone`, and clone helpers.
- [x] T015 Create `nib/checkpoint/snapshot.go` with `SnapshotStore` composing `nib/artifact` for
      BlobStore non-Git staging snapshots.
- [x] T016 Alias `internal/session.DiaryInput` to `nib/checkpoint.DiaryInput` using a real alias.
- [x] T017 Replace `internal/checkpoint/model.go` declarations with real aliases/forwards and keep
      the Git-aware `NodeStateStore` interface in `internal/checkpoint`.
- [x] T018 Change `internal/checkpoint.Manager` to compose `nib/checkpoint.SnapshotStore` while
      preserving all Git commit, push, alignment, and recovery behavior.

## Phase 5 — Verification and Documentation

- [x] T019 `gofmt -w` all touched packages; no formatting drift remains.
- [x] T020 `go build ./...` passes.
- [x] T021 `go test ./nib/artifact ./nib/checkpoint ./internal/artifact ./internal/checkpoint
      ./internal/worker/spec ./internal/session ./internal/actor/node -count=1` passes.
- [x] T022 `go run ./cmd/nibboundary ./nib/...` exits 0 with zero `[NIB001]` findings.
- [x] T023 `go run ./scripts/check-go-quality.go` passes (`gofmt`, `go vet ./...`, `nibboundary`,
      `go test ./... -count=1 -p 1`).
- [x] T024 Confirm no changes under `internal/daprhost`, `internal/actor/**`, `internal/actorrt`,
      `internal/actorspec`, `internal/specgen`, `internal/sandbox/**`, `internal/harness/**`,
      `internal/tool/**`, `internal/plan/**`, or `web/**`.
- [x] T025 Write the concise implementation summary with verification evidence to
      `/.sofa/artifacts/summary.md`.
