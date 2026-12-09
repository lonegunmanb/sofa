# Plan: Slice 143 — Taint/Toleration Primitives and `tolerations` HCL Schema, Apply-Time Evaluation, and `diverge` Contract

**Feature**: `specs/143-worker-and-merge-tolerations-schema-and-applyeval/`
**Spec**: [spec.md](./spec.md) · **Blueprint**: `docs/stage9/143-worker-and-merge-tolerations-schema-and-applyeval.md`
**Tasks**: [tasks.md](./tasks.md)

## 1. Approach

Bottom-up, one layer at a time, each step Red → Green:

1. **Primitives** (`internal/spec/taints.go`). Pure functions on `[]string` and `cty.Value`; the only
   place token syntax and the 64-entry cap live. Testable with table-driven unit tests, no HCL.
2. **Authoring schema** (`internal/worker/spec`, `internal/merge/spec`). Adds the attribute, normalizes
   static values at Plan time, and defers unknown values. Worker keeps a plain `[]string`; merge also
   captures the raw `cty.Value` and the source expression string (the streaming merge dispatch path
   re-evaluates from the expression).
3. **Plan projection** (`internal/planner/export.go`). Must be updated in the same change as the
   schema, otherwise a planned node silently drops `tolerations`.
4. **Apply-time evaluation** (`internal/applyeval`). Strict (`allowUnknown=false`) decode on both the
   non-deferred and deferred worker paths and on `EvalMergeBase`.
5. **Diverge** (`internal/diverge`). `self` snapshot, override surface, and dynamic-shard reverse
   rendering.

Each layer only depends on the ones above it; `internal/spec` imports nothing from `worker`,
`merge`, `applyeval`, or `diverge`.

## 2. Data flow

```
HCL source
  └─ worker/spec.Decode ──► Config.Tolerations (normalized)         [known]
        │                   *deferred = true                        [unknown]
        └─ merge/spec.Decode ─► Config.Tolerations / TolerationsVal / TolerationsExpr
  └─ planner.export ──► planned node config (tolerations, tolerations_expr, deferred_expression)
        └─ applyeval.EvalReadyWorker / EvalMergeBase
              ├─ non-deferred: Config.Tolerations ─► NormalizeTaintSet
              ├─ worker deferred: evaluated object ─► EvalTolerationsValue(false)
              └─ merge: TolerationsExpr ─► EvalTolerationsValue(false) ─► MaterializedMerge.Tolerations
  └─ diverge.ExportNodeHCL ──► editable HCL with tolerations
        └─ diverge.ApplyHCLOverride ──► `self.tolerations` snapshot + override re-decode
```

## 3. Contracts

### 3.1 Token grammar

`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$` — must start alphanumeric, then alphanumerics plus
`.`, `_`, `:`, `/`, `-`; total length ≤ 128 bytes. Empty and >128 are rejected before the regex so
the error text is deterministic.

### 3.2 Set semantics

`NormalizeTaintSet` validates each token, dedupes, sorts ascending, and enforces
`len(distinct) <= 64`. Duplicates never count toward the cap (`64 distinct + duplicates` passes).

### 3.3 Unknown handling matrix

| Layer | `allowUnknown` | Unknown result |
|---|---|---|
| `worker/spec.Decode` | `true` | `*deferred = true` ⇒ `DeferredExpression` emitted |
| `merge/spec.Decode` | `true` | `TolerationsExpr` retained; planned `tolerations` empty |
| `applyeval` worker (plan + deferred object) | `false` | apply-time error |
| `applyeval` merge (`EvalMergeBase`) | `false` | apply-time error |

The element contract is order-sensitive: **null check → unknown check → type check → `AsString()`**.
Checking the type first would look sufficient (`cty.UnknownVal(cty.String).Type()` *is* `cty.String`)
and then panic in `AsString()`.

## 4. File-level change map

| File | Change |
|---|---|
| `internal/spec/taints.go` (new) | `MaxTaintsPerEntity`, `TaintTokenPattern`, `ValidateTaintToken`, `NormalizeTaintSet`, `ToleratesAll`, `EvalTolerationsValue` |
| `internal/spec/taints_test.go` (new) | Token tables, 128/129 boundary, 64/65 cap + duplicate-aware cap, `ToleratesAll` table, `EvalTolerationsValue` known/unknown/null/typed-unknown table |
| `internal/worker/spec/schema.go` | `workerAttributes += "tolerations"`; `Config.Tolerations`; `Clone`; `decodeCore` decode + defer |
| `internal/worker/spec/worker_test.go`, `dynamic_test.go`, `serialized_test.go` | Static normalize, invalid token, upstream-unknown defer, outer-block rejection |
| `internal/merge/spec/schema.go` | `mergeAttributes += "tolerations"`; `Config.Tolerations`/`TolerationsVal`/`TolerationsExpr`; `Clone` |
| `internal/merge/spec/schema_test.go` | Static and deferred merge tolerations |
| `internal/planner/export.go` | `encodeWorkerConfig`/`encodeMergeConfig` projection |
| `internal/planner/worker_test.go`, `dynamic_worker_merge_test.go` | Plan projection assertions |
| `internal/applyeval/eval.go` | `MaterializedMerge.Tolerations`; strict worker decode; `EvalMergeBase` evaluation; `validateMaterializedWorker` |
| `internal/applyeval/eval_test.go` | Agent-produced tolerations resolved at apply, invalid token rejected, merge tolerations |
| `internal/diverge/types.go` | `selfAttributeNames += "tolerations"` |
| `internal/diverge/merge_eval.go` | `fillWorkerSelf` + `buildSelfValue` merge branch |
| `internal/diverge/export_hcl.go` | `exportAttributeOrder` + `shardAttributeExpression` |
| `internal/diverge/export_hcl_test.go`, `merge_eval_test.go` | Export, `self.tolerations`, `concat` override, merge/replace modes |

## 5. Risk register

| Risk | Mitigation |
|---|---|
| Unknown element panics in `AsString()` | Frozen order: null → unknown → type → `AsString()`, plus a typed-unknown `cty.UnknownVal(cty.String)` test case |
| Plan silently drops `tolerations` | Plan-projection tests read the planned node config, not the HCL source |
| `DeferredExpression` not emitted when only `tolerations` is unknown | Explicit `*deferred = true` in `decodeCore` + test that asserts `DeferredExpression != ""` |
| Streaming merge dispatch never sees tolerations | Evaluate in `EvalMergeBase`, not only `EvalReadyMerge` |
| Outer-block acceptance drift | Negative tests on `dynamic_worker` / `serialized_worker` top-level `tolerations` |
| Actor/sandbox creep | Slice 143 touches no `internal/actor/*`, `internal/sandbox/*`, `internal/action/*`, `internal/trap/*` |

## 6. Verification

```bash
gofmt -s -w internal/spec internal/worker/spec internal/merge/spec internal/planner internal/applyeval internal/diverge
go vet ./...
go test ./internal/spec/... ./internal/worker/spec/... ./internal/merge/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/diverge/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```
