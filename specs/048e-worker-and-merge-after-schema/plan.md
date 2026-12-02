# Implementation Plan — Slice 048e

**Spec**: `specs/048e-worker-and-merge-after-schema/spec.md`
**Contract**: `specs/048e-worker-and-merge-after-schema/contracts/after-list.md`
**Blueprint**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3 item 3
**Testing**: Tier 1 only (pure unit tests). No integration tags, containers, or network.

## 1. Investigation

Read before scoping; no guesswork:

- `internal/worker/spec/schema.go`: `Config`, `workerAttributes`, `validateSchema`, `decodeCore`,
  `optionalBlockReference`, `ValidateBlockReference` (delegates to
  `internal/spec/upstream_ref.go:corespec.ValidateBlockReference`). The schema rejects unknown
  attributes in `validateSchema`; `after` must be added to `workerAttributes`.
- `internal/worker/spec/object_decode.go` / `object_source.go`: `DecodeWorkerObject(s)` renders
  each `workers` element as a synthesized `worker "<name>" { ... }` block via
  `buildWorkerObjectSource`. Every non-block member becomes an HCL attribute bound to the original
  `cty.Value` through `workerObjectBinder`. Therefore an element `after` flows through the worker
  schema automatically once `after` is allowed there. **No `object_source.go` hack is expected.**
- `internal/worker/spec/json_codec.go`: `Config.MarshalJSON`/`UnmarshalJSON` override every
  `cty.Value` field with `wireCtyValue`. A new `cty.Value` field not added there silently loses
  type/unknown information, so `After` must be overridden in both directions.
- `internal/merge/spec/schema.go`: `mergeAttributes`, `Config`, `MergeBlock.Decode`,
  `validateMergeSchema`. Merge already imports `workerspec`, so delegation is safe.
- `internal/planner/export.go`: `encodeWorkerConfig`, `encodeMergeConfig`,
  `encodeDynamicWorkerConfig`, `exportNode`. Dynamic workers export the raw `workers` value.
- `internal/plan/codec.go` + `internal/plan/model.go`: generic type-tagged JSON/msgpack node
  `Config` encoding; `"action"` is already a valid node kind.
- golden `block_register.go`: `refIters[refKeyword] = iterator(refKeyword, t.AddressLength())`.
  `action` blocks register `AddressLength() == 3`, so `after = [action.tool.list_files]` creates a
  real dependency edge and orders the action before the host node.
- cty `IsKnown` is shallow for collections; `IsWhollyKnown` is deep. Iterating a known tuple with
  unknown elements is safe, while an entirely unknown value is not iterable.

## 2. Change set

### 2.1 `internal/worker/spec/schema.go`

- `Config`: add `After cty.Value`.
- `workerAttributes`: add `"after": {}`.
- Add exported `const AfterActionKind = "action"`.
- Add exported helper:

  ```go
  func OptionalAfterList(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) (cty.Value, error)
  ```

  Logic (single source of truth):
  1. Missing attribute → `cty.NilVal`.
  2. Evaluate `attr.Expr.Value(ctx)`; return diagnostics on error.
  3. Unmark deep; `NilVal`/null → `cty.NilVal`.
  4. Non list/tuple → `<scope> after must be a list or tuple of action block references, got <type>`.
  5. `!IsKnown()` → return the original value (deferred).
  6. `LengthInt() == 0` → `cty.EmptyTupleVal`.
  7. Iterate elements ascending; for each `!IsWhollyKnown()` element skip validation; otherwise
     require object, `kind` known string, `kind == "action"`, then delegate
     `corespec.ValidateBlockReference(elem, AfterActionKind, fmt.Sprintf("%s after element %d", scope, i))`.
  8. Return the original value.
- `decodeCore`: decode `after` with `OptionalAfterList(block, ctx, scope)` into `w.planned.After`
  (after the existing reference attributes).

### 2.2 `internal/merge/spec/schema.go`

- `Config`: add `After cty.Value`.
- `mergeAttributes`: add `"after": {}`.
- `MergeBlock.Decode`: decode with `workerspec.OptionalAfterList(expanded, baseCtx, scope)` next to
  the other attributes; store on `cfg.After`.
- `validateMergeSchema` is unchanged and keeps rejecting unknown attributes.

### 2.3 `internal/worker/spec/json_codec.go`

- `Config.MarshalJSON`: encode `c.After` and add `After *wireCtyValue`.
- `Config.UnmarshalJSON`: decode `wire.After` into `c.After`.
- `merge/spec` has no custom codec; leave it alone.

### 2.4 `internal/planner/export.go`

- `encodeWorkerConfig`: add `"after"` to the returned object with `cty.NilVal` normalized to
  `cty.EmptyTupleVal`.
- `encodeMergeConfig`: same.
- `encodeDynamicWorkerConfig`: no change (raw `workers` already carries element `after`).

### 2.5 `internal/plan/codec.go`

Expected **no change**. Only touch it if tests 13–15 fail for a genuine structural reason.

## 3. Data flow

```
HCL attribute after
  -> golden block.Attributes()["after"]
  -> OptionalAfterList (worker; merge delegates)
       evaluate -> normalize NilVal/null -> type gate -> IsKnown guard -> element loop
       -> known elements: object -> kind=="action" -> corespec.ValidateBlockReference
  -> Config.After (original cty.Value)
  -> planner encodeWorkerConfig / encodeMergeConfig -> node Config "after" attr
       (NilVal -> EmptyTupleVal)
  -> plan.Marshal (generic msgpack, type-tagged) -> .sofaplan
  -> plan.Unmarshal -> node Config "after" recovered
```

`dynamic_worker` path:

```
workers list element { after = ... }
  -> buildWorkerObjectSource binds the tuple as attribute `after`
  -> synthesized worker block decodes identically
  -> DynamicConfig.Workers keeps the raw evaluated list (element after included)
  -> encodeDynamicWorkerConfig emits raw workers
```

## 4. TDD ordering

Red first, then Green, per task group:

1. Worker helper + schema tests (1–7) — Red, then implement helper + `workerAttributes` +
   `decodeCore`.
2. Dynamic worker element tests (8–9) — Red, expect no production change beyond (1); confirm the
   synthesized-block path works.
3. Merge tests (10–12) — Red, then merge wiring delegation.
4. Planner round-trip tests (13–16) — Red, then JSON codec override + planner export attributes.

After Green: refactor helper naming/diagnostics duplication only, with the full suite green.

## 5. Decisions

- **Ordering deferred.** `0..i-1` predecessor ordering and cross-action diagnostics are not
  implemented here; they are `048f`/`050`. This slice only validates element shape.
- **Single helper.** `OptionalAfterList` + `AfterActionKind` live in `workerspec`; merge delegates.
- **No `object_source.go` hack.** `dynamic_worker` support must fall out of the worker schema. Only
  touch `object_decode.go`/`object_source.go` if a failing test proves a genuine gap, and record the
  reason here. **Confirmed:** the Red output for the dynamic_worker fixtures was
  `unsupported argument "after" in worker block`, i.e. element `after` already reaches the worker
  schema through the synthesized block. Neither file was modified.
- **`HasAttribute("kind")` guard required.** QC round 1 added coverage for an object type with no
  `kind` attribute; the first run panicked in `cty.Value.GetAttr` ("value has no attribute of that
  name"). `validateAfterElement` now checks `Type().HasAttribute("kind")` before `GetAttr` and
  reports `(missing kind)`. The same panic reproduced through the merge and `dynamic_worker`
  carriers, so the fix is exercised on all three.
- **Knownness gate is shallow.** Deferral applies when the whole value or an individual element is
  itself unknown (`IsKnown() == false`), not when a known object merely carries unknown attributes.
  Planned block values always carry unknown `commit_sha`/`work_branch`/`artifact`, so an
  `IsWhollyKnown()` gate would have silently disabled the `kind` check on every real reference; the
  merge wrong-kind test proved this.
- **No frozen-doc edits.** `docs/hcl-contract.md` is untouched.
- **No runtime wiring.** `internal/applyeval` is untouched; `After` is not consumed at runtime in
  this slice.
