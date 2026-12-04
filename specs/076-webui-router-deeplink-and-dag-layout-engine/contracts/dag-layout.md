# Contract: `web/src/lib/dagLayout.ts`

Pure module. Imports only `type { NodeRunSummary, NodeStatus }` from `../api/types`. No Vue, no DOM,
no `window`.

## Constants

```ts
export const CARD_COLLAPSED_W = 258
export const CARD_COLLAPSED_H = 88
export const CARD_EXPANDED_W = 456
export const CARD_EXPANDED_H = 336
export const PORT_OFFSET_Y = 44
export const RANK_GAP_X = 96
export const NODE_GAP_Y = 22
export const PADDING_LEFT = 80
export const PADDING_TOP = 76
export const COMPOUND_THRESHOLD = 6
```

## Types

```ts
export interface DagLayoutNode { /* see data-model.md §2 */ }
export interface DagLayoutEdge { /* see data-model.md §3 */ }
export interface DagRankGuide { rank: number; x: number; w: number }
export interface DagLayoutResult {
  nodes: DagLayoutNode[]
  boxes: Map<string, DagLayoutNode>
  edges: DagLayoutEdge[]
  rankGuides: DagRankGuide[]
  worldWidth: number
  worldHeight: number
  collapsedGroupCount: number
}
```

## `buildDagLayout(nodes, expandedAddrs, unfoldSucceededGroups)`

```ts
export function buildDagLayout(
  nodes: NodeRunSummary[],
  expandedAddrs: ReadonlySet<string> = new Set(),
  unfoldSucceededGroups = false
): DagLayoutResult
```

Pipeline (deterministic; input order irrelevant):

1. **Canonicalize** — id = `canonical_address || address`; dedupe (first wins); sort by id.
2. **Dynamic-child detection** — `parent_dynamic_addr` set, or `id` ends with `]` and contains `[`
   whose base prefix exists in the graph.
3. **Parent injection** — a dynamic child without its parent in `depends_on` gains it.
4. **Fold** — for each `dynamic_worker` parent with `> COMPOUND_THRESHOLD` foldable children
   (`SUCCEEDED`, not expanded, `unfoldSucceededGroups === false`), replace them with
   `${P}["+succeeded_group"]` (`kind = 'compound_group'`, `status = 'SUCCEEDED'`,
   `label = '+ N 个已完成并行切片'`, `deps = [P]`). `collapsedGroupCount` sums folded children.
5. **Re-sink** — a non-child dependent `M` of `P` swaps the `P` dep for all visible children of `P`.
6. **Rank** — cycle-safe longest path, `rank = max(dep.rank + 1)`, roots `0`.
7. **Order** — rank 0 by id; rank `r > 0` by `(barycenter ASC, id ASC)`, where barycenter is the mean
   normalized ordinal of the deps that sit in the **immediately preceding** column `r - 1`
   (skip-rank edges are ignored), `Infinity` when no dep occupies `r - 1`.
8. **Columns** — `w[r] = 456` iff a non-compound expanded node sits in rank `r`, else `258`;
   `x[0] = PADDING_LEFT`, `x[r] = x[r-1] + w[r-1] + RANK_GAP_X`.
9. **Rows** — `h = 336` for expanded non-compound nodes, else `88`;
   `colH = Σh + max(0, n-1) * NODE_GAP_Y`; `maxColH = max(600, …colH)`;
   `spineY = PADDING_TOP + maxColH / 2`; stack from `spineY - colH / 2` with `+ h + NODE_GAP_Y`.
10. **Edges** — `sx = src.x + src.w`, `sy = src.y + 44`, `tx = dst.x`, `ty = dst.y + 44`,
    `dx = max(48, (tx - sx) * 0.5)`, `path = 'M sx sy C (sx+dx) sy, (tx-dx) ty, tx ty'`.
    Sorted by key.
11. **World** — `worldWidth = max(x + w) + PADDING_LEFT`,
    `worldHeight = max(y + h) + PADDING_TOP` (both strict lower bounds over every box).

Invariants:

- Any two boxes are disjoint (`a.x + a.w <= b.x || b.x + b.w <= a.x || a.y + a.h <= b.y ||
  b.y + b.h <= a.y`, with at least one strict inequality when the gap is non-zero).
- Per-column expansion shifts every later column by exactly `456 - 258 = 198`.
- `sy - source.y === 44` and `ty - target.y === 44` for every edge, expanded or not.
- Shuffled input ⇒ identical coordinates and identical `buildDagGeometryKey`.
- Cycles never recurse forever.
- Folded children are absent from `nodes`, `boxes`, and `edges`.

## `buildDagGeometryKey(nodes, expandedAddrs, unfoldSucceededGroups)`

```ts
export function buildDagGeometryKey(
  nodes: NodeRunSummary[],
  expandedAddrs: ReadonlySet<string> = new Set(),
  unfoldSucceededGroups = false
): string
```

Structure-only projection (see data-model §7), `JSON.stringify`-ed with nodes and deps sorted.

- Ignores `current_epoch`, `work_branch`, `commit_sha`, `error_message`, and status transitions among
  non-`SUCCEEDED` dynamic children.
- Changes when `depends_on`, `parent_dynamic_addr`, the expanded set, fold eligibility, or
  `unfoldSucceededGroups` change.

## `computeCausalSubgraph(nodes, focusId?)`

```ts
export function computeCausalSubgraph(
  nodes: DagLayoutNode[],
  focusId?: string
): { connectedNodeIds: Set<string>; connectedEdgeKeys: Set<string> }
```

- One pass builds `depsById: Map<string, string[]>` and `dependentsById: Map<string, string[]>`.
- Walk up over `depsById` and down over `dependentsById`, each node expanded at most once per
  direction → `O(V + E)`. The downward walk keeps its **own** visitation set, so a back-edge node
  already reached by the ancestor walk still expands its remaining dependents (cycle tolerance).
- `connectedNodeIds` = focus ∪ ancestors ∪ descendants.
- `connectedEdgeKeys` = edges whose source and target are both in `connectedNodeIds`.
- No focus / unmatched focus → two empty sets.
