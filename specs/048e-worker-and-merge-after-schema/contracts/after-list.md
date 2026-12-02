# Contract — `after` list decoding (Slice 048e)

Status: **FROZEN** by this slice. `internal/worker/spec` (top-level `worker` and
`dynamic_worker` elements) and `internal/merge/spec` (`merge`) MUST implement exactly this
contract. Ordering rules are intentionally **not** part of this contract.

## 1. Attribute

- Name: `after` (`lower_snake_case`), optional on `worker`, on every `dynamic_worker` `workers`
  element, and on `merge`.
- The attribute is additive to the existing block schema; omitting it is always valid.

## 2. Single implementation

```go
const AfterActionKind = "action"

func OptionalAfterList(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) (cty.Value, error)
```

- Implemented once in `internal/worker/spec/schema.go`.
- `internal/merge/spec` delegates to it; the merge package MUST NOT duplicate the list decode or
  element validation.
- `internal/worker/spec` MUST NOT import `internal/action/spec` (import cycle). Structural checks
  use `internal/spec.ValidateBlockReference` with expected kind `"action"`.

## 3. Accepted value types

| Value | Result |
|-------|--------|
| attribute absent | `cty.NilVal`, no error |
| `null` | `cty.NilVal`, no error |
| `[]` (empty tuple) | `cty.EmptyTupleVal`, no error |
| empty list value | normalized to `cty.EmptyTupleVal`, no error |
| tuple | accepted; known elements validated |
| list | accepted; known elements validated |
| expression whose type is not yet known (e.g. `[for x in <unknown list> : ...]`) | deferred: `cty.DynamicPseudoType` passes the type gate when the value is unknown |
| anything else (string, number, object, set, unknown string, ...) | error `<scope> after must be a list or tuple of action block references, got <type>` |

`<type>` is `value.Type().FriendlyName()`.

## 4. Normalization

- Absent and explicit `null` both normalize to `cty.NilVal`.
- An empty collection normalizes to `cty.EmptyTupleVal` so the exported plan shape is stable.
- Non-empty values are stored as the **original** `cty.Value` (not rebuilt), preserving type,
  unknowns, and sensitivity marks.

## 5. Element validation

Index `i` ascends from `0`. Validation **fails fast** on the first error.

1. **Guard before iteration.** If the whole value is not `IsKnown()`, return it unfailingly.
   Never call `AsValueSlice()`/`LengthInt()` on an unknown-length collection. An unknown value
   whose type is `cty.DynamicPseudoType` (a `for` over an unknown collection) also passes the type
   gate so it can be deferred instead of misreported as a non-list.
2. **Per element: defer elements that are themselves unknown.** If an element is not `IsKnown()`
   (for example `[unknown_action_ref]` or a `for` element that is still pending), skip its
   validation. Unknown elements are stored losslessly; validation is deferred to a later slice.
   Note: an element that is a **known object carrying unknown attributes** (the normal shape of a
   planned block value, which always has unknown `commit_sha`/`work_branch`) IS validated — the
   `kind` check must still run for real references.
3. **Non-object element.** A known element that is null or not an object type fails with
   `<scope> after element <i> must be an action block reference, got <type>`.
4. **Missing/non-string kind.** A known object element whose `kind` attribute is absent from the
   object type, `null`, unknown, or not a `string` fails with
   `<scope> after element <i> must be an action block reference (missing kind)`. An object type
   without a `kind` attribute MUST be rejected by the type check, never by an unchecked
   `GetAttr("kind")` that panics.
5. **Wrong kind.** A known non-`"action"` kind fails with
   `<scope> after element <i> must reference an action block, got kind %q`.
6. **Structural reference.** An `action` element then delegates to
   `internal/spec.ValidateBlockReference(element, AfterActionKind, fmt.Sprintf("%s after element %d", scope, i))`
   and propagates its error unchanged (it validates non-empty string `address`, kind agreement,
   etc.).

## 6. Scope strings

- `worker`: `fmt.Sprintf("worker %q", name)` (the existing worker `fail(...)` style). The
  `dynamic_worker` synthesized block keeps this shape, naming the element.
- `merge`: `fmt.Sprintf("merge %q", name)`.

## 7. Ordering is NOT enforced here

This contract validates **shape only**. It intentionally does **not** enforce:

- that `after[i]` only references actions appearing at `0..i-1`;
- cross-action duplicate detection;
- that an action only appears once in the chain;
- any expression dependency ordering.

Those belong to `048f` / `050`. A plan that lists actions out of dependency order decodes
successfully in this slice as long as every element is a valid action reference.

## 8. Transport invariants

- `workerspec.Config` JSON: `After` is transported through `wireCtyValue` in both
  `MarshalJSON` and `UnmarshalJSON`; a config whose `after` holds an unknown element must marshal
  without error.
- `mergespec.Config` JSON: no custom codec; plain field transport.
- `.sofaplan`: `encodeWorkerConfig` and `encodeMergeConfig` expose `after`, normalizing
  `cty.NilVal` to `cty.EmptyTupleVal`. `encodeDynamicWorkerConfig` needs no change because it
  emits the raw `workers` value. Round-trip through `plan.Marshal`/`plan.Unmarshal` must preserve
  the tuple, its `kind` and `address`.
