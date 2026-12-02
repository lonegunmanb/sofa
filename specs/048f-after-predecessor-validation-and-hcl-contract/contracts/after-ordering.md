# Contract — Plan-time `after` ordering and forbidden action-output reads (Slice 048f)

Status: **FROZEN** by this slice. `internal/planner` MUST implement exactly this contract at
`SofaConfig.Init` time, before any block decoding. Ordering validation is additive to the 048e
shape contract (`specs/048e-worker-and-merge-after-schema/contracts/after-list.md`).

## 1. Element indexing

- `i` is the **0-based position in the statically visible list**, not a source line or
  expression offset.
- For a conditional `after = cond ? [a, b] : [c]` the two branches are validated as two
  independent chains: `[a, b]` (indices 0, 1) and `[c]` (index 0). A read is satisfied iff its
  predecessor occurs earlier **in the same branch**.
- A parenthesised list `( ... )` is unwrapped before indexing; indices are unchanged.
- A `dynamic_worker` `workers` list is indexed by element position; the `after` chain of element
  `e` is indexed from 0 within that element.

HCL caveat: `hclsyntax.ConditionalExpr.Value` unifies both branch result types unconditionally,
even when the condition is known. Branches that mix different action object types (for example a
`github_pr` element and a `tool` element) unify to `list(map(string))` and are then rejected by the
**048e** shape gate (`after element 0 must be an action block reference, got map of string`)
before R1 ever runs. Statically expressible conditional chains therefore use action elements of the
same type (e.g. two `action "tool"` blocks); R1's branch-wise walking is independent of that.

## 2. Chain element identity

For each `exprs[i]`:

1. `hcl.AbsTraversalForExpr(exprs[i])`.
2. Accept only: root `action`, `TraverseAttr` at position 1, `TraverseAttr` at position 2.
3. An optional `TraverseIndex` after position 2 is allowed and **ignored** (`for_each` instance
   keys do not create distinct chain positions).
4. Anything else (`source.x`, `local.x`, `worker.x`, an expression, an unknown shape) means the
   element is not a resolvable action reference: leave the element alone (048e still owns "element
   must reference an action block").
5. Resolve `keys[i] = "action.<t>.<n>"` against the module's action index. If the key is not in
   the index, skip all ordering checks for that element (golden/048e own undeclared/registration
   errors).

## 3. Reads of an action block (R1)

When validating element `i`, scan the resolved action block's raw expressions:

- outer attributes in **sorted name order** (`for_each`, `depends_on`, `precondition`, `tool`,
  `timeout`, `env_refs`, `sandbox`, `config`-related outer attributes, ...);
- nested blocks recursively (`config {}`, `retry {}`, `precondition {}`, `dynamic {...}`).

Every traversal with root `action`, `TraverseAttr` at 1 and 2, and any suffix
(`.attr`, `[index]`, `[index].attr`, or nothing) is a read of `action.<x>.<y>`.

## 4. R1 resolution algorithm

For a read `ref` at element position `i`:

1. If `ref` is not in the action index → skip the read (unknown action).
2. If any position `p < i` has `keys[p] == ref` → satisfied, continue.
3. Else if the minimum position `p > i` with `keys[p] == ref` exists → **out-of-order** error
   naming `p`.
4. Else if `keys[i] == ref` → **self-reference** error.
5. Else → **missing predecessor** error naming position `i`.

Only the first violation is reported (fail fast). Elements are visited in ascending index order
and reads in sorted order, so the reported diagnostic is deterministic.

### Exact messages

```
%s after element %d (%s) reads %s output, but %s is declared later at position %d; %s must appear before position %d
```

```
%s after element %d (%s) reads %s output, but %s is not listed in the same after list; add %s before position %d
```

```
%s after element %d (%s) reads its own %s output; action outputs are only readable by actions listed before it in the same after list
```

Placeholders, in order: scope, element index, element key, read key, read key, later position,
read key, element index. Scope is `worker "<name>"`, `merge "<name>"` or
`dynamic_worker "<name>" workers element <index>`.

## 5. Forbidden runtime-output reads (R2)

Applies to every block of the module whose `Type != "action"`.

1. Walk attributes in sorted name order and nested blocks recursively, building a dotted path
   (`prompt`, `system_prompt`, `target_branch`, `qc.criteria`, ...).
2. Skip the top-level `after` attribute on `worker` / `merge`.
3. For `dynamic_worker`, walk each statically visible `workers` element member (via
   `hcl.ExprMap`), skipping the `after` member; the diagnostic path is `workers element <i>
   <member>`.
4. For every traversal produced by the expression, reject when it is shaped:
   - root `action`,
   - `TraverseAttr` at 1 and 2,
   - then **either** `TraverseAttr` at 3 **or** `TraverseIndex` at 3 followed by `TraverseAttr`.
5. A bare three-segment `action.<t>.<n>` (no attribute, no index+attribute) is a **legal** block
   reference and MUST never be rejected by R2.

### Exact message

```
%s %s reads %s output outside after; action runtime outputs may only be read by an action listed later in the same after list
```

Placeholders: scope, attribute path, action address.

## 6. Accepted / rejected case matrix

| Case | HCL | Result |
|------|-----|--------|
| Ordered worker chain | `after = [action.github_pr.open, action.tool.notify]`, `notify.config.path = action.github_pr.open.pr_url` | accepted |
| Ordered merge chain | same chain on `merge` | accepted |
| Ordered dynamic_worker element chain | same chain in a `workers` element | accepted |
| Transitive chain | `audit` reads `notify.result`, `notify` reads `open.pr_url`, `after = [open, notify, audit]` | accepted |
| Conditional branches ordered | `after = flag ? [notify, audit] : [notify]` (same action type) | accepted |
| Reverse order | `after = [notify, open]` with `notify` reading `open.pr_url` | rejected (forward read, position 1) |
| Missing predecessor | `after = [notify]` with `notify` reading `open.pr_url` | rejected (not listed) |
| Self reference | `after = [notify]`, `notify` reads `notify.result` | rejected (own output) |
| Conditional reverse branch | `after = flag ? [audit, notify] : [notify]` with `audit` reading `notify.result` | rejected (branch walked even when `flag = false`) |
| Computed list | `after = [for a in [open, notify] : a]` | accepted (deferred) |
| Read in `worker.prompt` | `prompt = "see ${action.github_pr.open.pr_url}"` | rejected |
| Read in `merge.target_branch` | `target_branch = action.github_pr.open.pr_url` | rejected |
| Read in `dynamic_worker` element `prompt` | `prompt = action.github_pr.open.pr_url` | rejected |
| Read in nested gate | `qc { criteria = ... }` without reads | accepted |
| Bare ref in `after` | `after = [action.tool.notify]` | never rejected by R2 |

## 7. Static-analysis deferrals

The following are **silently skipped** at Plan time and enforced at runtime by 050:

- `after` chains that are comprehensions (`[for ...]`), function calls, `local`/`variable`/
  `module` references, templates or any non-tuple/conditional shape;
- chain elements that are not statically resolvable action block references;
- reads of actions that are not declared in the same module;
- reads inside an `action` block that is **not** listed in any `after` chain (documented gap;
  050 injects the real `caller` and the earlier-step outputs at runtime, and 049 owns the
  per-action runtime semantics).
