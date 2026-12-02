# Feature Specification — Slice 048e: optional `after` schema on `worker`, `dynamic_worker` elements and `merge`

**Feature directory**: `specs/048e-worker-and-merge-after-schema/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3 item 3
**Predecessors**: `specs/048a-action-spec-registry-and-decoding/` (`action.<type>.<name>`),
`specs/048b-action-tool-and-sandbox-defaults/`, `specs/048c-applyeval-three-segment-addressing/`,
`specs/048d-actor-three-segment-refs-and-preflight/`
**Follow-ups**: `048f` (same-chain `0..i-1` ordering diagnostics), `049` (action runtime),
`050` (`after` chain execution), `048g` (`docs/hcl-contract.md`)

## 1. Problem

Stage 5 gives workflows post-step action chains expressed as `after = [...]` on the host node.
Slice 048a–048d already registered `action "<type>" "<name>"` blocks, three-segment addressing,
and actor-side reference extraction. The host blocks themselves still reject `after`:

- `internal/worker/spec/schema.go` does not list `after` in `workerAttributes`, so a top-level
  `worker` block fails with `unsupported argument "after"`.
- `dynamic_worker` elements are rendered into a synthesized worker block
  (`buildWorkerObjectSource`), so they inherit the same rejection.
- `internal/merge/spec/schema.go` does not list `after` in `mergeAttributes`.

There is also no lossless carrier for `after` through JSON `Config` transport or `.sofaplan`
serialization, so even a decoded chain would be dropped before the runtime slice can use it.

This slice is a pure **schema/decoding + plan round-trip** slice. It makes `after` a recognized,
validated optional attribute everywhere it belongs and guarantees it survives export.

## 2. Scope

### In scope

1. Decode optional `after` on a top-level `worker` block, store it on `workerspec.Config.After`.
2. Decode optional `after` on a `dynamic_worker` `workers` list element (through the synthesized
   worker block; no `object_source.go` special case unless a test proves a genuine gap).
3. Decode optional `after` on a `merge` block, store it on `mergespec.Config.After`.
4. Validate the shape of every plan-time-known `after` element:
   - the value must be a list or tuple;
   - each known element must be an object with a known string `kind == "action"`;
   - structural reference checks (`address` non-empty string, etc.) delegate to
     `internal/spec.ValidateBlockReference`.
5. Preserve `after` losslessly through:
   - `workerspec.Config` JSON transport (`MarshalJSON`/`UnmarshalJSON` `wireCtyValue` overrides);
   - `.sofaplan` `plan.Marshal` → `plan.Unmarshal` for `worker`, `dynamic_worker` and `merge`.

### Explicitly out of scope (do NOT implement in this slice)

- Same-chain predecessor ordering validation (`after[i]` may only reference `after[0..i-1]`), any
  `0..i-1` rule, and any cross-action duplicate/ordering diagnostics. These belong to `048f`/`050`.
- Any edits to `docs/hcl-contract.md` or other frozen contract docs.
- Any runtime execution of an after-chain (no `internal/applyeval/after.go`, no scheduler/DAG
  behaviour, no `AfterChain`, no plan→runtime `after` wiring in `internal/applyeval/eval.go`; setting
  `After` inside `decodeWorkerConfigFromPlanVal` is not part of this slice).
- No new HCL block types and no golden capability re-implementation.

## 3. Acceptance scenarios (from `docs/stage5/048` §3 item 3, schema-decoding subset)

> `worker`（顶层块与 `dynamic_worker` 对象元素）及 `merge` 接受可选 `after`（列表/元组，省略或 `[]` 表示无后置步骤）；
> 当 `after` 元素在 Plan 期已知时，每个元素必须是 `kind == "action"`（Stage 8 扩 `"trap"`）的块对象；

Expanded for this slice:

- A `worker` with `after = [action.tool.notify]` decodes successfully and keeps a tuple of length
  one whose element has `kind == "action"` and `address == "action.tool.notify"`.
- A `worker` with no `after`, `after = []`, or `after = null` means "no post-steps"; absent/null
  normalize to `cty.NilVal`, `[]` normalizes to a known empty tuple.
- A non-list `after` fails with
  `<scope> after must be a list or tuple of action block references, got <type>`.
- A known element that is not an object fails with
  `<scope> after element <i> must be an action block reference, got <type>`.
- A known object element whose `kind` is not `"action"` fails with
  `<scope> after element <i> must reference an action block, got kind "<kind>"`.
- Unknown `after` values (unknown list, or an element over an unknown collection) are preserved
  without element validation and never panic.
- The same rules apply to `dynamic_worker` `workers` elements and to `merge`.
- `after` survives `Config` JSON round-trip and `.sofaplan` Marshal→Unmarshal for all three
  carriers.

## 4. User stories

### US1 — Top-level `worker` accepts `after`

**As** a workflow author **I want** to write `after = [action.tool.notify]` on a `worker` **so
that** the plan records the post-step chain instead of rejecting the attribute.

**Acceptance**
- `after` is optional and additive to the existing worker schema.
- Known elements must be `action` block-reference objects.
- The decoded value is stored on `Config.After` and exported into the plan node config.

### US2 — `dynamic_worker` elements accept `after`

**As** a workflow author **I want** each `workers = [{ ... }]` element to carry its own `after`
**so that** every generated worker instance can declare a distinct post-step chain.

**Acceptance**
- The element value flows through the synthesized worker block and is validated by the same
  worker schema.
- An invalid element reports the worker-object scope and element index.
- The raw `workers` value exported by `encodeDynamicWorkerConfig` keeps the element `after`.

### US3 — `merge` accepts `after`

**As** a workflow author **I want** to write `after = [action.github_pr.open]` on `merge` **so
that** the merge can publish a post-merge action.

**Acceptance**
- `after` is optional and additive to the existing merge schema.
- Validation is delegated to the shared worker helper (no duplicated logic).
- Unknown merge attributes are still rejected.
- The decoded value is stored on `Config.After` and exported into the plan node config.

## 5. Success criteria

- `after` decodes and validates on `worker`, `dynamic_worker` elements and `merge` with clear
  element-indexed diagnostics; non-action kinds and non-list values are rejected.
- `after` survives JSON `Config` transport and `.sofaplan` Marshal→Unmarshal losslessly for all
  three carriers.
- No ordering validation, no frozen-contract edits, no runtime chain execution, no golden
  re-implementation.
- All Tier 1 gates (`gofmt -l .`, `go vet ./...`, `go test ./... -count=1`) pass.
