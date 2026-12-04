# Data Model: 076 Router + `dagLayout`

## 1. `ParsedRoute` (`web/src/router.ts`)

```ts
export type RouteName = 'runs' | 'run-detail' | 'decisions' | 'settings'

export interface ParsedRoute {
  name: RouteName
  runId?: string
  nodeAddr?: string // decoded, trimmed, non-empty; only for 'run-detail'
}
```

| Field | Presence | Source |
|---|---|---|
| `name` | always | `'/runs'`/`'/'` → `runs`; `'/runs/{id}'` → `run-detail`; `'/decisions'` → `decisions`; `'/settings'` → `settings`; fallback `runs` |
| `runId` | `run-detail` only | `decodeURIComponent` of the path suffix |
| `nodeAddr` | `run-detail` and non-blank `?node=` | `new URLSearchParams(search).get('node')?.trim()` (single decode) |

Reactive state:

```ts
currentHref: Ref<string>            // window.location.pathname + window.location.search
currentRoute = computed(() => parseRunHref(currentHref.value))
```

## 2. `DagLayoutNode`

```ts
export interface DagLayoutNode {
  id: string                 // canonical id; compound => `${parentAddr}["+succeeded_group"]`
  node?: NodeRunSummary      // undefined for a compound node
  label: string              // last address segment, or `+ N 个已完成并行切片`
  modulePrefix: string       // id.slice(0, id.lastIndexOf('.'))
  kind: string               // `compound_group` for a folded group
  status: NodeStatus         // `SUCCEEDED` for a compound node
  epoch: number              // NodeRunSummary.current_epoch, max over groupedNodes for a compound
  deps: string[]             // effective upstream ids, sorted, deduped, graph-internal only
  isCompoundGroup: boolean
  groupedNodes?: NodeRunSummary[]
  x: number
  y: number
  w: number
  h: number
  rank: number
}
```

Geometry key fields: `id → { x, y, w, h, rank }`.

## 3. `DagLayoutEdge`

```ts
export interface DagLayoutEdge {
  key: string                // `${sourceId}->${targetId}`
  sourceId: string
  targetId: string
  sourceStatus: NodeStatus
  targetStatus: NodeStatus
  path: string               // `M sx sy C c1x sy, c2x ty, tx ty`
  sx: number                 // source.x + source.w
  sy: number                 // source.y + PORT_OFFSET_Y (44)
  tx: number                 // target.x
  ty: number                 // target.y + PORT_OFFSET_Y (44)
}
```

## 4. `DagRankGuide`

```ts
export interface DagRankGuide {
  rank: number
  x: number   // rankX[rank]
  w: number   // 456 if any expanded non-compound node in the column, else 258
}
```

`rankGuides[i].x` is strictly increasing.

## 5. `DagLayoutResult`

```ts
export interface DagLayoutResult {
  nodes: DagLayoutNode[]          // rank asc, then y asc, then id asc
  boxes: Map<string, DagLayoutNode> // id -> the same node object
  edges: DagLayoutEdge[]          // sorted by key
  rankGuides: DagRankGuide[]
  worldWidth: number              // max(x + w) + PADDING_LEFT
  worldHeight: number             // max(y + h) + PADDING_TOP
  collapsedGroupCount: number     // total children folded into compound nodes
}
```

## 6. Fold / re-sink state

```ts
interface FoldDecision {
  parentId: string
  foldable: NodeRunSummary[]   // eligible children (> COMPOUND_THRESHOLD to trigger)
  compoundId: string           // `${parentId}["+succeeded_group"]`
  visibleChildIds: string[]    // sorted: surviving children + compound id
}
```

Invariants:

- A child is foldable iff `status === 'SUCCEEDED'`, `!expandedAddrs.has(childId)`,
  `unfoldSucceededGroups === false`, and its parent is a `dynamic_worker`.
- A compound node exists iff `foldable.length > COMPOUND_THRESHOLD (6)`.
- Folded children never appear in `nodes` or `boxes`.
- A dependent `M` of a `dynamic_worker` parent `P` is re-sunk onto every visible child of `P` only
  when `M` is not itself a child of `P`.

## 7. `buildDagGeometryKey` shape

```ts
{
  version: 'dag-geom-v1',
  unfoldSucceededGroups: boolean,
  nodes: [
    {
      id: string,
      kind: string,
      parent: string,        // parent_dynamic_addr ?? ''
      deps: string[],        // raw depends_on, sorted
      expanded: boolean,
      dynamic: boolean,      // dynamic-child detection result
      foldEligible: boolean  // dynamic && status === 'SUCCEEDED'
    }
  ]                         // sorted by id
}
```

Serialized with `JSON.stringify` → byte-identical for structural equality.

## 8. `computeCausalSubgraph`

```ts
{
  connectedNodeIds: Set<string>
  connectedEdgeKeys: Set<string>  // `${sourceId}->${targetId}` where both endpoints are connected
}
```

Empty sets when `focusId` is absent or unmatched. Adjacency is built once, and the upward and
downward walks track visitation independently so cycles still yield reachable descendants.
