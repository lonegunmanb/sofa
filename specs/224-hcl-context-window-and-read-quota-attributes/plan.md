# Plan — Slice 224

## Technical Approach

1. Extend `workerspec.Config` and `QCConfig` with the new numeric fields and QC explicit-set
   flags. Add `"context_window"`, `"auto_compact_token_limit"`, and `"read_only_call_cap"` to
   the worker schema whitelist and `"context_window"` / `"auto_compact_token_limit"` to the QC
   whitelist.
2. Add a small `decodeContextAndReadQuotaAttrs` helper in `schema.go` and a QC counterpart in
   `qc.go`. Both use positive-integer validation and enforce
   `auto_compact_token_limit <= context_window` when both are present.
3. Extend `EffectiveSessionSettings` with `ContextWindow` and `AutoCompactTokenLimit`, and
   implement same-model/heterogeneous-model inheritance in `EffectiveQCSettings`.
4. Export the new fields from `internal/planner/export.go` for static workers and QC blocks,
   including explicit-set flags for QC round-trip fidelity.
5. In `internal/applyeval/eval.go`, decode the new attributes from plan values and deferred
   objects/QC sub-blocks with matching positive-integer and ordering validation. Keep
   `decodeWorkerConfigFromPlanVal` under the 80-line cap by placing the new reads in a helper.
6. In `internal/diverge`, add the attributes to the export orders, render them only when
   `> 0`, expose them in `self` snapshots, and allow override merging through the existing
   schema-driven decoder. Update the documented self attribute list if needed for
   `self.context_window` override expressions.
7. Follow Red → Green → Refactor: add the required failing tests, implement, then run the
   slice acceptance commands and the repo quality gate.

## Files to Modify

- `internal/worker/spec/schema.go`
- `internal/worker/spec/qc.go`
- `internal/worker/spec/session_settings.go`
- `internal/worker/spec/json_codec.go` (verify transparent JSON round-trip)
- `internal/planner/export.go`
- `internal/applyeval/eval.go`
- `internal/diverge/export_hcl.go`
- `internal/diverge/merge_eval.go`
- `internal/worker/spec/worker_test.go`
- `internal/worker/spec/session_settings_test.go`
- `internal/applyeval/eval_test.go`
- `internal/diverge/merge_eval_test.go`

## Constitution Check

- Golden HCL decoding/meta-attribute filtering remains delegated to `golden` helpers.
- `nib/**`, `proto/**`, harness plugins, and parallel sibling slices are untouched.
- No `//nolint` suppression is introduced; helper functions keep complexity within limits.
- Spec-first artifacts precede production code and tests precede implementation.
