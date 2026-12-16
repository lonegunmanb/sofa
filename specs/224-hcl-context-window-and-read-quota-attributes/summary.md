# Slice 224 Implementation Summary

## Implemented
- Added optional positive-integer HCL attributes on `worker` (and `dynamic_worker`/`serialized_worker` element templates):
  - `context_window` (`int64 > 0`)
  - `auto_compact_token_limit` (`int64 > 0`, must not exceed `context_window` when both are set)
  - `read_only_call_cap` (`int > 0`)
- Added `qc` attributes `context_window` and `auto_compact_token_limit` with explicit-set flags; `read_only_call_cap` remains rejected in `qc`.
- Validation treats missing/`null` as `0` and rejects zero, negative, fractional, non-number, and inverted threshold values with precise diagnostics.
- Extended `EffectiveQCSettings` with heterogeneous-model-safe inheritance: worker window settings are inherited only when QC is absent, blank-model, or uses the same trimmed model; explicit QC values override; lowering the window clears an inherited auto-compact limit unless QC set its own.
- Propagated the fields through planner `cty` export, apply-time static/plan-archive and deferred dynamic/serialized worker plus QC decoding/validation, and `sofa diverge` override merging, `self` snapshot exposure, and positive-only HCL rendering.
- `internal/worker/spec/json_codec.go` required no change: the alias-based `Config`/`QCConfig` JSON codecs preserve the new scalar fields transparently, verified by round-trip tests.

## Files Changed
- `internal/worker/spec/schema.go`
- `internal/worker/spec/qc.go`
- `internal/worker/spec/session_settings.go`
- `internal/planner/export.go`
- `internal/applyeval/eval.go`
- `internal/diverge/export_hcl.go`
- `internal/diverge/merge_eval.go`
- `internal/diverge/types.go`
- `internal/worker/spec/worker_test.go`
- `internal/worker/spec/session_settings_test.go`
- `internal/applyeval/eval_test.go`
- `internal/diverge/merge_eval_test.go`
- `specs/224-hcl-context-window-and-read-quota-attributes/{spec.md,plan.md,tasks.md,summary.md}`

## Verification
- `go test ./internal/worker/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/diverge/... -count=1` — PASS.
- `golangci-lint run -c .golangci.yml ./internal/worker/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/diverge/...` — 0 issues.
- `go run ./scripts/check-go-quality.go` — PASS (exit 0; lint 0 issues and full repository test suite green).
- Parallel-sibling isolation preserved: no changes under `proto/**`, `pkg/harnessplugin/**`, `nib/**`, `plugins/**`, or `internal/worker/runner/**`.
