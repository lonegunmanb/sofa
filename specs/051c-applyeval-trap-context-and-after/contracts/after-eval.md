# Contract — trap-aware `after`-chain evaluation (Slice 051c)

Extends `specs/050a-applyeval-after-chain/contracts/after-eval.md`. Signatures are unchanged.

## 1. Signatures (unchanged)

```go
const AfterKindAction = "action"
const AfterKindTrap   = "trap"

type AfterStepSpec struct {
	Index   int    // 0-based position in the host's after list; preserved verbatim
	Kind    string // "action" or "trap"
	Address string // e.g. action.github_pr.open / trap.human.review / trap.human.review[blue]
}

func EvalAfterChain(ctx *hcl.EvalContext, host AfterHost) ([]AfterStepSpec, error)

func EvalAfterStepConfig(
	ctx *hcl.EvalContext,
	planned *plan.Plan,
	step AfterStepSpec,
	caller CallerState,
	predecessors []AfterStepOutput,
) (cty.Value, error)
```

## 2. Chain normalization

1. `AfterStepSpec.Kind ∈ {"action","trap"}`; any other kind is rejected.
2. The parsed `address` root must equal `Kind` (`action.*` for `action`, `trap.*` for
   `trap`) and carry a non-empty type label.
3. Chain order/index are preserved verbatim; no sort/dedup.
4. Absent/null/empty `after` → empty result, no error.

## 3. Step evaluation

`EvalAfterStepConfig` dispatches on `step.Kind`:

### `action` — unchanged semantics

Byte-for-byte the `050a` behaviour: find the exact `action` plan node; no `config {}` or a
blank `config_expr` → `cty.EmptyObjectVal`; otherwise parse
`"{\n" + config_expr + "\n}"`, evaluate in the child context, require a wholly-known
object with the same messages as `050a`.

### `trap` — new branch

Find the exact `trap` plan node. The returned object is **wholly known** and contains:

| Key | Type | Present |
| --- | --- | --- |
| `address` | known string | always |
| `kind` | `"trap"` | always |
| `type` | known string (`human`/`timer`/`probe`/`github_pr`) | always |
| `name` | known string | always |
| `prompt` | known non-empty string | `human` only |
| `bind_sha` | known string or `null` string | `human` only |
| `artifacts` | tuple of object(s) with non-empty `name`/`path`; empty tuple when unset | `human` only |

- `prompt`: parse `prompt_expr` and evaluate it in the child context; when the expression is
  blank, fall back to the stored `prompt` attribute. The result must be a known non-empty
  string.
- `bind_sha`: blank `bind_sha_expr` → `cty.NullVal(cty.String)`; otherwise the evaluated
  value must be a known string or null.
- `artifacts`: blank `artifacts_expr` → `cty.EmptyTupleVal`; otherwise the evaluated value
  must be a wholly-known list/tuple/set of objects with non-empty `name` and `path`.
- `timer` / `probe` / `github_pr`: return **metadata only** (no `prompt`/`bind_sha`/`artifacts`
  key). `input_expr`, `pr_number_expr`, and `source_expr` are deliberately **not** evaluated
  here (owned by `052`).

## 4. Child context & predecessors

1. A fresh `ctx.NewChild()` is created; only `caller`, `action`, and `trap` are overridden.
   `var`/`local`/`source`/`each`/functions resolve through the parent.
2. The parent `ctx.Variables` is never mutated.
3. Predecessors must satisfy `0 <= Step.Index < step.Index`; otherwise
   `applyeval: after step %q received out-of-order predecessor at index %d`.
4. A predecessor's `Step.Kind` must equal the parsed `address` root, otherwise
   `%s after element %d has invalid %s address %q` (scope `after step %q`).
5. An `action` predecessor patches the `action` root; a `trap` predecessor patches the
   `trap` root. Both roots are always patched before evaluation, so an action step can read
   earlier `trap.*` outputs and a trap step can read earlier `action.*` outputs.
6. Sibling / future instance outputs are never injected (fresh maps per call).

## 5. Verbatim diagnostics (added/changed by this slice)

| Situation | Message |
|---|---|
| element kind not action/trap | `%s after element %d must reference an action or trap block, got kind %q` |
| element address root ≠ kind, or no type label | `%s after element %d has invalid %s address %q` (kind substituted) |
| non-list `after` | `%s after must be a list or tuple of action or trap block references, got %s` |
| step node kind ≠ step kind (action) | `applyeval: after step %q is not an action block` |
| step node kind ≠ step kind (trap) | `applyeval: after step %q is not a trap block` |
| unknown plan node | `applyeval: after step %q is not present in the plan` |
| unsupported step kind | `applyeval: after step %q kind %q is not supported` |
| forward/negative predecessor | `applyeval: after step %q received out-of-order predecessor at index %d` |
| predecessor address/kind mismatch | `%s after element %d has invalid %s address %q` |
| non-object `after` element | `%s after element %d must be an action block reference, got %s` (unchanged `050a` diagnostic) |
| blank/unknown prompt | `applyeval: after step %q prompt is not a known non-empty string` |
| bad `bind_sha` | `applyeval: after step %q bind_sha is not a known string or null` |
| non-list/unknown `artifacts` | `applyeval: after step %q artifacts is not a known list of artifact objects` |
| bad `artifacts` entry | `applyeval: after step %q artifacts entry must be an object with non-empty string name and path` |
| prompt/expression parse/eval diags | `applyeval: parse %s for after step %q: %w` / `applyeval: evaluate %s for after step %q: %w` (`%s` = `prompt`/`bind_sha`/`artifacts`) |

All `050a` diagnostics not listed above are unchanged.

## 6. Published trap values (`BuildEvalContext`)

`BuildEvalContext` publishes `trap.<type>.<name>` synthesized from planned trap nodes:

- keys equal `trapspec.TrapConfig.Value()` for that type (see
  `specs/051a-.../contracts/trap-values.md`), **without** golden's `id`;
- `address` comes from the node `Config["address"]` (bracketed for instances), falling back
  to `node.Address`;
- `type` from `Config["type"]`, falling back to the parsed type label;
- `name` from `nodeSimpleName(node, Config["name"])`;
- `github_pr.pr_number` is the planned number when present and non-null (known or unknown),
  otherwise `cty.UnknownVal(cty.Number)`;
- a plan without trap nodes publishes `trap == cty.EmptyObjectVal`.
