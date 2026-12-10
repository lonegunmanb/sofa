# Implementation Plan: Preserve `writable_paths` nil-vs-empty through plan → apply (Issue #47)

**Feature Directory**: `specs/fix-issue47-writable-paths-nil-roundtrip/`

## Approach

1. **Encode** — `internal/planner/export.go` uses the already-present `optionalStringListVal`
   helper for `writable_paths` in `encodeWorkerConfig`.
2. **Decode** — `internal/applyeval/eval.go` uses `readOptionalStringSlice(attrOrNil(...))` in
   `decodeWorkerConfigFromPlanVal`; `decodeWorkerConfigFromDeferredObject` assigns the decoded value
   whenever the deferred object actually contains `writable_paths` (so an evaluated `null` clears
   it instead of retaining the planned value).
3. **Diverge** — add `optionalStringListValue` alongside `stringListValue` in
   `internal/diverge/merge_eval.go` and use it for `self.writable_paths`; add
   `optionalStringListExpression` in `internal/diverge/export_hcl.go` so a nil config renders
   `null` when the attribute is present and is omitted when it is not.
4. **Tests** — Tier 1 round-trip tests in `internal/applyeval/eval_test.go` (plan → archive →
   `EvalReadyWorker`/`EvalDynamicWorkerList` → `ComputeWorkspaceMounts`) and unit tests in
   `internal/diverge`.

## Design notes

- `nil` and `[]` are distinct Go values, so no schema or runtime change is needed; only the
  encode/decode boundary must stop collapsing them.
- `cty.NullVal(cty.List(cty.String))` is already handled by the plan codec (msgpack) and by the
  `diverge`/`applyeval` optional decoders.
- `decodeOptionalStringSliceVal` returns `nil` for null and a non-nil empty slice for `[]`, which is
  exactly the required tri-state.

## Risks

- A deferred object that omits `writable_paths` must keep the planned value; only an explicit
  member (including `null`) overrides it. Guarded by `hasAttr`.
