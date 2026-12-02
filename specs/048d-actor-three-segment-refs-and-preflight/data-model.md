# Data Model — Slice 048d

This slice adds no persisted schema. It only extends in-memory reference extraction.

## 1. Reference sets

| Type | Producer | Consumer |
|------|----------|----------|
| ordered `[]string` of block addresses | `collectExprBlockRefsOrdered` (`internal/actor/run`) | merge candidate ordering |
| `map[string]struct{}` of host env names | `ExtractNodeEnvRefs` / `ExtractPlanEnvRefs` (`internal/actor/config`) | `sofa server` Preflight `RequiredKeys` |
| `(string, ok)` block address | `referencedBlockAddress` (`internal/actor/config`) | deferred `workers_expr` resolution |

## 2. Block ref grammar

```
RootKind       := "action" | "trap"
BlockRef       := RootKind "." type "." name
                | root "." attr            # legacy two-segment
type, name,    := hcl.TraverseAttr
attr
Trailing       := TraverseIndex | TraverseAttr | ...   # ignored for BlockRef
```

- `action` / `trap` need `len(traversal) >= 3`.
- Any other root keeps the historical `root.attr` (two segments) result.

## 3. Action node attributes read by the extractors

From the `.sofaplan` action `Config` written by `encodeActionConfig`:

| attribute | type | use |
|-----------|------|-----|
| `env_refs` | map(string) | action's own required host keys |
| `tool_id` | string | resolved through `lookupToolSpec` + `resolveToolNode` |
| `sandbox` | object `{address, kind, ...}` | resolved through `resolveRefAddr` |
| `type` / `name` | string | informational |
| `config_expr` | string | not read by reference extraction |

## 4. Node kinds

`plan.validNodeKinds` already contains `action`. `trap` is **not** a plan kind in this slice; its
grammar is reserved and exercised only through the unexported helper.

## 5. Preflight invariants

- `ExtractPlanEnvRefs` is the union, sorted and de-duplicated, of every node's refs across the
  root plan and nested module plans, now including `action` `env_refs` and the `external_tool`
  `env_refs` an action reaches through `tool_id`.
- `planHasHostSandbox` is unchanged: it recurses over all nodes and returns true for the first
  `sandbox` node whose runtime is `host`, regardless of how that sandbox was referenced.