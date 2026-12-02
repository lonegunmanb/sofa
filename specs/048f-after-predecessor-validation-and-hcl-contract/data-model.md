# Data Model — Slice 048f

All structures below are **planner-internal and transient**. This slice persists nothing: there is
no `.sofaplan` schema change, no `Config` field change, no node config attribute and no plan model
change.

## 1. `actionIndex`

```go
// key: "action.<type>.<name>" from the raw block labels.
actionIndex map[string]*golden.HclBlock
```

- Built from `preparedBlocks` where `block.Type == "action" && len(block.Labels) == 2`.
- Key: `"action." + block.Labels[0] + "." + block.Labels[1]`.
- Labels are `[type, name]`. Single-label blocks are represented as `["", name]`, so the builder
  never assumes `Labels[0] != ""`; a single-label block simply produces `action..name` and will not
  match a three-segment reference.
- Used only to resolve which raw `action` block a chain element refers to so R1 can scan its
  expressions. Absent keys (undeclared actions, actions in another module, `for_each` instance
  keys) are skipped; existence/registration errors stay with golden and 048e.

## 2. `afterChain`

```go
type afterChain struct {
    scope string          // "worker \"w\"" / "merge \"m\"" / "dynamic_worker \"d\" workers element 0"
    exprs []hcl.Expression // statically visible elements in declaration order
}
```

- One `afterChain` per statically visible branch of the chain.
- `exprs[i]` is element index `i`; the index is 0-based within the **branch/slice**, not within
  the source conditional.
- Produced by `staticAfterChains` (worker/merge `after`) and the `dynamic_worker` element walker
  via `staticTupleBranches`, one chain per statically visible tuple/conditional branch.
- Conditional expressions yield one chain per branch; each branch is validated independently.
- Non-static shapes never produce a chain (silent deferral).

## 3. `actionOutputRead`

```go
type actionOutputRead struct {
    ref  string // "action.<type>.<name>" of the read
    attr string // dotted attribute path inside the action block, e.g. "config.path"
}
```

- `ref` is derived from any traversal with root `action` and `TraverseAttr` at positions 1 and 2.
- `attr` is diagnostic breadcrumb only (which expression inside the action block performed the
  read); it does not affect the ordering rule.

## 4. `dynamicWorkerAfterChain`

```go
type dynamicWorkerAfterChain struct {
    element int              // 0-based workers element index
    scope   string           // "dynamic_worker \"<name>\" workers element <i>"
    exprs   []hcl.Expression // the element's static `after` elements
}
```

Only static `workers` tuples (or conditional branches of them) produce these. Elements whose
object cannot be parsed with `hcl.ExprMap`, and workers expressions that are `for` expressions,
function calls or references, are skipped.

## 5. Static-analysis deferral table

| Shape | R1 (ordering) | R2 (outside `after`) | Reason |
|-------|---------------|----------------------|--------|
| `after = [a, b]` | validated | skipped (`after` attribute/key excluded) | static tuple |
| `after = ( ... )` | validated | skipped | parenthesis unwrapped |
| `after = cond ? [a, b] : [a]` | each branch validated independently | skipped | static conditional |
| `after = [for x in xs : x]` | skipped | skipped | comprehension is not statically enumerable |
| `after = local.chain` / `var.chain` / `module.m.out` | skipped | skipped | value known only at Apply/runtime |
| `after = concat(...)` / function call | skipped | skipped | not statically enumerable |
| `after = []` / omitted / `null` | no chain (nothing to validate) | skipped | no post steps |
| chain element `source.x` / `local.x` / non-action | element skipped | not applicable | 048e owns "must reference an action block" |
| chain element `action.x.y` with no matching block | element skipped | not applicable | golden owns undeclared/registration errors |
| `action.<t>.<n>.<attr>` in a non-`action` block | not applicable | rejected | runtime-output read outside `after` |
| `action.<t>.<n>[<key>].<attr>` in a non-`action` block | not applicable | rejected | indexed runtime-output read |
| bare `action.<t>.<n>` in `after` | validated as a chain element | never rejected | legal block reference |
| bare `action.<t>.<n>` in `depends_on` | skipped (not a chain) | never rejected (3 segments, no attribute) | legal block reference |
| reads inside an `action` block that is not in any `after` chain | skipped | skipped (action blocks excluded) | documented gap closed by 050 runtime caller injection |
| `dynamic_worker` `after` key | validated | skipped (member excluded) | static element chain |
| `dynamic_worker` element member other than `after` | not applicable | rejected | runtime-output read outside `after` |

## 6. Diagnostics (frozen; see `contracts/after-ordering.md`)

| Rule | Template |
|------|----------|
| R1 forward | `%s after element %d (%s) reads %s output, but %s is declared later at position %d; %s must appear before position %d` |
| R1 missing | `%s after element %d (%s) reads %s output, but %s is not listed in the same after list; add %s before position %d` |
| R1 self | `%s after element %d (%s) reads its own %s output; action outputs are only readable by actions listed before it in the same after list` |
| R2 | `%s %s reads %s output outside after; action runtime outputs may only be read by an action listed later in the same after list` |

Scope strings: `worker "<name>"`, `merge "<name>"`,
`dynamic_worker "<name>" workers element <index>`.

## 7. As-built mapping

The concepts above are implemented with these concrete (unexported) named types in
`internal/planner/action_after.go`; nothing is exported and no type crosses a package boundary.

| Concept | Implementation |
|---------|----------------|
| `actionIndex` | `actionBlocksByAddress(blocks) map[string]*golden.HclBlock` — local variable `index` |
| `afterChain` | `type afterActionChain struct { scope string; exprs []hcl.Expression }` |
| `dynamicWorkerAfterChain` | folded into `afterActionChain`: `dynamic_worker` elements are tagged with the `dynamic_worker "<name>" workers element <i>` scope, so one type covers all three callers |
| `actionOutputRead` | not materialised as a struct: read detection returns `(ref string, attr string)` via `actionOutputReadAddress` / `actionBlockOutputReads`; the diagnostic path string is the breadcrumb |
| top-level entry | `validateActionAfterChains(blocks []*golden.HclBlock) error` |

## 8. Explicit non-goals

No persistent state, no plan schema change, no runtime chain execution, no ordering of actions
outside a caller-declared `after` chain, no `trap` support, no decode/export change.
