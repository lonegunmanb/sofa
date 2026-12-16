# Slice 224 — HCL Context Window and Read Quota Attributes

## Overview

Add optional context-window and read-budget attributes to `worker` (including
`dynamic_worker` and `serialized_worker` element templates) and `qc` HCL blocks, and
propagate them through plan export, apply-time evaluation, and `sofa diverge`
override/export paths.

## Requirements

1. **Worker attributes**
   - `context_window` (`int64 > 0`): physical session context window in tokens.
   - `auto_compact_token_limit` (`int64 > 0`): explicit auto-compaction threshold; when both
     are set, it must not exceed `context_window`.
   - `read_only_call_cap` (`int > 0`): writable Work-phase capped read-only budget.
   - Missing or explicit `null` values decode to `0` (runtime default strategy).
   - Explicit zero, negative, fractional, or non-number values fail Plan validation with a
     positive-integer diagnostic.
   - `auto_compact_token_limit > context_window` fails with a precise diagnostic.
   - New `Config` fields round-trip through JSON without changing legacy payloads.

2. **QC attributes and heterogeneous model inheritance**
   - `qc` accepts `context_window` and `auto_compact_token_limit` (`int64 > 0`) with
     `ContextWindowSet` / `AutoCompactTokenLimitSet` flags and the same positive-integer and
     threshold relationship validation when both are explicitly set.
   - `EffectiveQCSettings` inherits worker context settings only when QC is nil, has a blank
     model, or uses the same trimmed model as the worker.
   - A heterogeneous QC model must not inherit the worker's context window or compaction limit
     unless QC explicitly declares them.
   - An explicit QC `context_window` overrides inheritance; if it is lower than an inherited
     auto-compaction limit that QC did not explicitly set, that inherited limit is cleared.
   - An explicit QC `auto_compact_token_limit` overrides inheritance.

3. **Planner / ApplyEval / Diverge alignment**
   - Plan export includes `context_window`, `auto_compact_token_limit`, and
     `read_only_call_cap` on worker configs, and `context_window` plus
     `auto_compact_token_limit` (and their explicit-set flags) on QC configs.
   - Apply-time evaluation of dynamic/serialized worker elements and QC sub-blocks reads and
     validates the new attributes, including deferred worker objects.
   - `sofa diverge` renders the new attributes only when their values are greater than zero,
     exposes them in the read-only `self` snapshot, and allows overriding them in worker/QC
     override blocks with the same validation.

## Non-Goals / Constraints

- Do not modify `proto/**`, `pkg/harnessplugin/**`, `nib/harness/**`, `nib/session/**`, or
  `plugins/**`.
- Do not add `context_window` to `model_provider`.
- Do not modify `internal/worker/runner/**` or `nib/**` (wired by slice 225).
- Delegate HCL meta-attribute filtering to `golden`; do not reimplement its behavior.
- All production Go code must pass `.golangci.yml` (`funlen <= 80`, `gocognit <= 30`).

## Acceptance Criteria

- `TestWorkerSpec_ContextWindowAndReadQuotaValidation` covers defaults/null, exact decode,
  JSON round-trip, and invalid zero/negative/fractional/limit-order values.
- `TestEffectiveQCSettings_HeterogeneousModelDoesNotInheritWorkerContextWindow` covers blank
  QC model inheritance, heterogeneous model non-inheritance, and explicit QC override.
- `TestApplyEvalAndDiverge_ContextWindowRoundTrip` covers dynamic-worker evaluation and a
  `sofa diverge` override setting `context_window` end-to-end.
- `go test ./internal/worker/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/diverge/... -count=1` passes.
- `go run ./scripts/check-go-quality.go` passes.
