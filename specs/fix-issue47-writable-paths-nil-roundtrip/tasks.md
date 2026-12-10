# Tasks: Preserve `writable_paths` nil-vs-empty through plan → apply (Issue #47)

**Feature Directory**: `specs/fix-issue47-writable-paths-nil-roundtrip/`

## Phase 1 — Red: Tier 1 tests first

- [x] T001 `internal/applyeval/eval_test.go`: round-trip tests for omitted `writable_paths`
      (`nil` → `/workspace:rw` + `.git:ro`) and explicit `[]` (non-nil empty → `/workspace:ro`)
      through `ExportPlan` → `.sofaplan` archive → `EvalReadyWorker` → `ComputeWorkspaceMounts`.
- [x] T002 `internal/applyeval/eval_test.go`: the same tri-state assertion for a planned
      `dynamic_worker` element after archive save/load.
- [x] T003 `internal/diverge`: `self.writable_paths` keeps `null` for nil and `[]` for an explicit
      empty slice; the dynamic-shard reverse render emits `null` instead of `[]` for a present
      attribute whose planned value is nil.

## Phase 2 — Green: implementation

- [x] T004 `internal/planner/export.go`: `writable_paths` → `optionalStringListVal(cfg.WritablePaths)`.
- [x] T005 `internal/applyeval/eval.go`: static decode → `readOptionalStringSlice(attrOrNil(...))`;
      deferred decode → assign when the attribute is present, including `null`.
- [x] T006 `internal/diverge/merge_eval.go`: `optionalStringListValue` for `self.writable_paths`.
- [x] T007 `internal/diverge/export_hcl.go`: `optionalStringListExpression` for `writable_paths`.

## Phase 3 — Refactor & verify

- [x] T008 `gofmt` clean, `go vet ./...`, `go test ./... -count=1`, and
      `go run ./scripts/check-go-quality.go` all pass.
- [x] T009 Write `/.sofa/artifacts/summary.md` with the change summary and verification evidence.

## Verification evidence

- `go test ./internal/planner ./internal/applyeval ./internal/diverge -count=1` → all `ok`.
- `go run ./scripts/check-go-quality.go` → gofmt clean, `go vet ./...` clean, `go test ./...` green.
