# Data Model — Slice 048e

This slice adds one in-memory field to two decoded config structs and no persisted schema beyond
the already-generic plan node `Config` value. No `internal/plan` structural change is expected.

## 1. `Config.After` (worker and merge)

| Struct | Field | Go type | Zero value | Meaning |
|--------|-------|---------|------------|---------|
| `workerspec.Config` | `After` | `cty.Value` | `cty.NilVal` | optional post-step action chain |
| `mergespec.Config` | `After` | `cty.Value` | `cty.NilVal` | optional post-step action chain |

### Normalization matrix

| HCL | Decoded `After` | Notes |
|-----|-----------------|-------|
| attribute omitted | `cty.NilVal` | no post-steps |
| `after = null` | `cty.NilVal` | explicit null normalizes to absent |
| `after = []` | `cty.EmptyTupleVal` | known empty tuple (`LengthInt() == 0`) |
| `after = [action.tool.notify]` | tuple `[object]` (original value) | validated, stored losslessly |
| `after = var.unknown_after` (`cty.UnknownVal(cty.List(actionObjectType))`) | unknown list value | not `cty.NilVal`, not wholly known, not validated |
| `after = [for ... over unknown ...]` | unknown value (often `cty.DynamicPseudoType`) | element validation deferred, stored losslessly |
| `after = [action.tool.notify]` where the element is a known object with unknown attributes | tuple `[object]` | `kind` still validated; unknowns carried through |

The original `cty.Value` is stored (not rebuilt) so sensitivity marks and unknown elements survive.

## 2. `after` element shape (plan-time known action reference)

An `action` block value is a `cty.Object` exposing at least:

| Attribute | Type | Required by this slice |
|-----------|------|------------------------|
| `kind` | `string` | yes, must equal `"action"` |
| `address` | `string` | yes, non-empty (delegated to `corespec.ValidateBlockReference`) |
| `type` | `string` | no (action-type label, e.g. `tool` / `github_pr`) |
| `name` | `string` | no (action name label) |
| action-specific attributes (`url`, `ref`, `commit_sha`, `result`, `pr_number`, `pr_url`, ...) | any | no; carried through untouched |

`internal/worker/spec` must **not** import `internal/action/spec`: `action/spec` already imports
`workerspec`, so a reverse import would cycle. Structural checks use the generic
`internal/spec.ValidateBlockReference` with expected kind `"action"`.

## 3. Shared decoding helper

```go
const AfterActionKind = "action"

// OptionalAfterList decodes the optional `after` attribute of a host block.
// scope is the caller-provided block scope, e.g. `worker "w"` or `merge "m"`.
func OptionalAfterList(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) (cty.Value, error)
```

`internal/merge/spec` delegates to `workerspec.OptionalAfterList`; the logic is implemented once.

## 4. Diagnostics

`<scope>` is `worker "<name>"` for top-level and `dynamic_worker`-synthesized workers (the
synthesized block is still a worker block, so it reports `worker "<element-name>"`) and
`merge "<name>"` for merges.

| Condition | Message |
|-----------|---------|
| value is not a list or tuple | `<scope> after must be a list or tuple of action block references, got <type>` |
| known element is not an object (or is null) | `<scope> after element <i> must be an action block reference, got <type>` |
| known object element has no `kind` attribute in its type | `<scope> after element <i> must be an action block reference (missing kind)` |
| `kind` is null | `<scope> after element <i> must be an action block reference (missing kind)` |
| `kind` is unknown | `<scope> after element <i> must be an action block reference (missing kind)` |
| `kind` is non-string | `<scope> after element <i> must be an action block reference (missing kind)` |
| element is `null` | `<scope> after element <i> must be an action block reference, got dynamic` |
| `kind == "action"` with an empty `address` | `<scope> after element <i> reference address must be a non-empty string` |
| `kind` is a different string | `<scope> after element <i> must reference an action block, got kind "<kind>"` |
| `kind == "action"` but structural reference invalid | delegated `corespec.ValidateBlockReference` message, prefixed with `<scope> after element <i>` |
| whole value unknown | no error; stored losslessly |
| element not known (itself unknown) | no error; element validation deferred |
| value type is `cty.DynamicPseudoType` and unknown (`for` over an unknown collection) | no error; stored losslessly |
| element is a known object with unknown attributes | validated normally (`kind` must still be `"action"`) |

`<type>` is `value.Type().FriendlyName()`. Iteration is guarded by `IsKnown()` before any
`AsValueSlice()` call so an unknown-length collection never panics.

## 5. Serialization carriers

| Carrier | Mechanism | Change |
|---------|-----------|--------|
| `workerspec.Config` JSON | `wireCtyValue` override in `MarshalJSON`/`UnmarshalJSON` | add `After` in both directions |
| `mergespec.Config` JSON | no custom codec; plain struct field | none expected |
| `.sofaplan` worker node | `encodeWorkerConfig` object attribute `after` | add attribute, `cty.NilVal` → `cty.EmptyTupleVal` |
| `.sofaplan` merge node | `encodeMergeConfig` object attribute `after` | add attribute, `cty.NilVal` → `cty.EmptyTupleVal` |
| `.sofaplan` dynamic_worker node | `encodeDynamicWorkerConfig` emits raw `workers` | none; element `after` is already in the raw value |
| `.sofaplan` node config encoding | generic type-tagged msgpack (`internal/plan/codec.go`) | none expected |

## 6. Explicit non-goals

No ordering (`0..i-1`) validation, no duplicate/cross-action ordering diagnostics, no
`docs/hcl-contract.md` edit, and no runtime `AfterChain` execution. Those are `048f`/`050`.
