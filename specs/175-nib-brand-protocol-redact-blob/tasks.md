# Tasks — Slice 175: `nib/brand` + L0 leaf packages

TDD order: each new behavior gets its failing test before the implementation. Pure package moves
carry their existing tests with them, so no behavior can silently change. All tasks are complete and
verified.

## Phase 1 — Red: `nib/brand` literal + defaulting tests

- [x] T001 Create `nib/brand/config_test.go` (`package brand_test`) asserting
      `brand.DefaultSofa()` equals exactly `"sofa"`, `"sofa-pubsub"`, `"sofa"`, `"SOFA_VAR_"`,
      `".sofaplan"`, `"sofa_"`, `"/.sofa"` for the seven frozen fields.
- [x] T002 Pin value semantics: `DefaultSofa()` returns a fresh value, so mutating one result cannot
      leak into the next call.
- [x] T003 Pin `Config.WithDefaults()`: `Config{}` and an all-whitespace `Config` both normalize to
      `DefaultSofa()`, while a non-blank override (`AppName = "nib"`, `ToolPrefix = "nib_"`) is
      preserved verbatim.

## Phase 2 — Green: `nib/brand`

- [x] T004 Create `nib/brand/config.go` with the frozen `Config` struct (`AppName`, `PubSubName`,
      `EventTopicPrefix`, `EnvVarPrefix`, `PlanExtension`, `ToolPrefix`, `ContainerRootDir`),
      `DefaultSofa()`, and `WithDefaults()`. No sofa imports.
- [x] T005 Verify `go test ./nib/brand/ -count=1` passes.

## Phase 3 — Move `internal/protocol` → `nib/protocol`

- [x] T006 Move `handoff.go`, `step_ctx.go`, `table.go`, `validate.go` into `nib/protocol/` unchanged
      (same package name `protocol`, same exported API, same transition tables).
- [x] T007 Move `handoff_test.go` into `nib/protocol/` unchanged so the unexported table assertions
      (`allHandoffBoundaries`, `countOutboxRows`, …) keep protecting the tables.
- [x] T008 Replace `internal/protocol` with `protocol_alias.go`: real aliases for
      `HandoffBoundary`, `AckVerdict`, `OutboxState`, `OutboxDirective`, `OutboxEnvelope`,
      `AckOutboxReq`, `AckOutboxResp`, `WakeEnvelope`, `MergeTrackState`, `MergeEvent`,
      `MergeTransition`, `OutboxTransitionKey`, `MergeTransitionKey`, `OutboxTable`, `MergeTable`,
      `Tables`, plus const re-export and forwards for `NewStepContext`, `NextBackoff`,
      `DefaultTables`, `LookupOutboxTransition`, `LookupMergeTransition`, `ValidateAllTables`,
      `ValidateTables`.

## Phase 4 — Move `internal/redact` → `nib/redact`

- [x] T009 Move `redactor.go` into `nib/redact/` unchanged (same redaction algorithm, same
      `Placeholder`, same `ScrubStreamChunk` holdback behavior).
- [x] T010 Move `redactor_test.go` into `nib/redact/` with the import rewritten to
      `github.com/lonegunmanb/sofa/nib/redact`.
- [x] T011 Replace `internal/redact` with `redact_alias.go`: `type Redactor = nibredact.Redactor`,
      `const Placeholder = nibredact.Placeholder`, `func New(...)` forward.

## Phase 5 — Move `internal/blob*` → `nib/blob*`

- [x] T012 Move `local.go`, `presign.go`, `store.go`, `fileops_unix.go`, `fileops_windows.go`,
      `permissions_unix.go`, `permissions_windows.go` into `nib/blob/`.
- [x] T013 Move `store_test.go` into `nib/blob/` with the import rewritten to
      `github.com/lonegunmanb/sofa/nib/blob`.
- [x] T014 Move `presigned/store.go` and `presigned/store_test.go` into `nib/blob/presigned/`,
      rewriting the `internal/blob` import to `nib/blob` in both files.
- [x] T015 Move `s3/store.go`, `s3/presign.go`, `s3/permissions_unix.go`, `s3/permissions_windows.go`,
      `s3/store_test.go`, `s3/presign_test.go`, `s3/store_integration_test.go` into `nib/blob/s3/`,
      rewriting `internal/blob` → `nib/blob` and the integration test's store import to
      `nib/blob/s3`.
- [x] T016 Replace `internal/blob` with `blob_alias.go`: aliases for `ObjectMeta`, `Store`,
      `PresignedURL`, `Presigner`, `LocalStore`; sentinel vars `ErrNotFound`, `ErrDigestMismatch`,
      `ErrInvalidKey`, `ErrUnsupportedOperation`, `ErrPresignerUnavailable`; `const
      DefaultPresignTTL`; forwards for `NewLocalStore`, `ValidateKey`, `ValidatePrefix`,
      `IsValidSHA256Hex`.
- [x] T017 Replace `internal/blob/presigned` with `presigned_alias.go`: aliases for `URLMinter`,
      `HeadURLMinter`, `Options`, `Store`; `New` forward.
- [x] T018 Replace `internal/blob/s3` with `s3_alias.go`: aliases for `Config`, `Store`; `NewStore`
      forward.

## Phase 6 — Verify

- [x] T019 `gofmt -l .` reports no files.
- [x] T020 `go build ./...` succeeds with zero call-site edits outside the five facade packages.
- [x] T021 `go vet ./nib/... ./internal/protocol/... ./internal/redact/... ./internal/blob/...`
      succeeds.
- [x] T022 `go run ./cmd/nibboundary ./nib/...` exits 0 with no `[NIB001]` finding (first real scan
      of a populated `nib/` tree).
- [x] T023 `go test ./nib/... ./internal/blob/... ./internal/protocol/... ./internal/redact/... -count=1`
      passes: `nib/blob`, `nib/blob/presigned`, `nib/blob/s3`, `nib/brand`, `nib/protocol`,
      `nib/redact` all `ok`.
- [x] T024 `go run ./scripts/check-go-quality.go` passes end to end (`gofmt`, `go vet ./...`,
      `nibboundary ./nib/...`, `go test ./... -count=1 -p 1`).
- [x] T025 Confirm the forbidden areas are untouched: no diff under `web/**`, `verification/**`,
      `internal/actor/**`, `internal/daprhost/**`, `internal/sandbox/**`, or `internal/harness*`.

## Phase 7 — Documentation

- [x] T026 Write the slice summary with verification evidence to `/.sofa/artifacts/summary.md`.
