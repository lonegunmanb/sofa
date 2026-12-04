import type { NodeRunSummary, NodeStatus } from '../api/types'

export const CARD_COLLAPSED_W = 258
export const CARD_COLLAPSED_H = 88
export const CARD_EXPANDED_W = 456
export const CARD_EXPANDED_H = 336
// Fixed in the header band centre so expanding a card never swings its incoming/outgoing edges.
export const PORT_OFFSET_Y = 44
export const RANK_GAP_X = 96
export const NODE_GAP_Y = 22
export const PADDING_LEFT = 80
export const PADDING_TOP = 76
// Fold homogeneous, anomaly-free completed slices only when they exceed this count.
export const COMPOUND_THRESHOLD = 6

export interface DagLayoutNode {
  id: string
  node?: NodeRunSummary
  label: string
  modulePrefix: string
  kind: string
  status: NodeStatus
  epoch: number
  deps: string[]
  isCompoundGroup: boolean
  groupedNodes?: NodeRunSummary[]
  x: number
  y: number
  w: number
  h: number
  rank: number
}

export interface DagLayoutEdge {
  key: string
  sourceId: string
  targetId: string
  sourceStatus: NodeStatus
  targetStatus: NodeStatus
  path: string
  sx: number
  sy: number
  tx: number
  ty: number
}

export interface DagRankGuide {
  rank: number
  x: number
  w: number
}

export interface DagLayoutResult {
  nodes: DagLayoutNode[]
  boxes: Map<string, DagLayoutNode>
  edges: DagLayoutEdge[]
  rankGuides: DagRankGuide[]
  worldWidth: number
  worldHeight: number
  collapsedGroupCount: number
}

interface WorkNode {
  id: string
  node?: NodeRunSummary
  label: string
  modulePrefix: string
  kind: string
  status: NodeStatus
  epoch: number
  deps: string[]
  isCompoundGroup: boolean
  groupedNodes?: NodeRunSummary[]
}

interface CompoundSpec {
  parentId: string
  compoundId: string
  folded: NodeRunSummary[]
}

function nodeId(n: NodeRunSummary): string {
  return n.canonical_address || n.address
}

function compareIds(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0
}

function labelOf(id: string): string {
  const at = id.lastIndexOf('.')
  return at < 0 ? id : id.slice(at + 1)
}

function prefixOf(id: string): string {
  const at = id.lastIndexOf('.')
  return at < 0 ? '' : id.slice(0, at)
}

function indexMap(ids: string[]): Map<string, number> {
  const map = new Map<string, number>()
  ids.forEach((id, index) => map.set(id, index))
  return map
}

function bracketBase(id: string): string | undefined {
  if (!id.includes('[') || !id.endsWith(']')) {
    return undefined
  }
  return id.slice(0, id.indexOf('['))
}

function buildIndex(nodes: NodeRunSummary[]): Map<string, NodeRunSummary> {
  const byId = new Map<string, NodeRunSummary>()
  for (const n of nodes) {
    const id = nodeId(n)
    if (!byId.has(id)) {
      byId.set(id, n)
    }
  }
  return byId
}

export function buildDagLayout(
  nodes: NodeRunSummary[],
  expandedAddrs: ReadonlySet<string> = new Set<string>(),
  unfoldSucceededGroups = false
): DagLayoutResult {
  const byId = buildIndex(nodes)

  const parentOf = (n: NodeRunSummary): string | undefined => {
    if (n.parent_dynamic_addr) {
      return n.parent_dynamic_addr
    }
    const base = bracketBase(nodeId(n))
    return base && byId.has(base) ? base : undefined
  }

  const childrenByParent = new Map<string, NodeRunSummary[]>()
  for (const n of byId.values()) {
    const parent = parentOf(n)
    if (!parent || !byId.has(parent)) {
      continue
    }
    const bucket = childrenByParent.get(parent) ?? []
    bucket.push(n)
    childrenByParent.set(parent, bucket)
  }

  const hidden = new Set<string>()
  const compounds = new Map<string, CompoundSpec>()
  const visibleChildrenByParent = new Map<string, string[]>()
  let collapsedGroupCount = 0

  for (const parentId of [...childrenByParent.keys()].sort(compareIds)) {
    const parent = byId.get(parentId)!
    if (parent.kind !== 'dynamic_worker') {
      continue
    }
    const children = [...childrenByParent.get(parentId)!].sort((a, b) =>
      compareIds(nodeId(a), nodeId(b))
    )
    const foldable = unfoldSucceededGroups
      ? []
      : children.filter((child) => child.status === 'SUCCEEDED' && !expandedAddrs.has(nodeId(child)))

    let visible: string[]
    if (foldable.length > COMPOUND_THRESHOLD) {
      const compoundId = `${parentId}["+succeeded_group"]`
      compounds.set(compoundId, { parentId, compoundId, folded: foldable })
      const foldedIds = new Set(foldable.map(nodeId))
      for (const id of foldedIds) {
        hidden.add(id)
      }
      collapsedGroupCount += foldable.length
      visible = [
        ...children.filter((child) => !foldedIds.has(nodeId(child))).map(nodeId),
        compoundId
      ]
    } else {
      visible = children.map(nodeId)
    }
    visibleChildrenByParent.set(parentId, visible)
  }

  const work = new Map<string, WorkNode>()
  for (const n of byId.values()) {
    const id = nodeId(n)
    if (hidden.has(id)) {
      continue
    }
    work.set(id, {
      id,
      node: n,
      label: labelOf(id),
      modulePrefix: prefixOf(id),
      kind: n.kind,
      status: n.status,
      epoch: n.current_epoch ?? 0,
      deps: (n.depends_on ?? []).filter((dep) => byId.has(dep)),
      isCompoundGroup: false
    })
  }

  for (const spec of compounds.values()) {
    work.set(spec.compoundId, {
      id: spec.compoundId,
      node: undefined,
      label: `+ ${spec.folded.length} 个已完成并行切片`,
      modulePrefix: prefixOf(spec.parentId),
      kind: 'compound_group',
      status: 'SUCCEEDED',
      epoch: Math.max(0, ...spec.folded.map((child) => child.current_epoch ?? 0)),
      deps: [spec.parentId],
      isCompoundGroup: true,
      groupedNodes: spec.folded
    })
  }

  // A dynamic child that omits its coordinator from depends_on still hangs off it.
  for (const entry of work.values()) {
    if (entry.isCompoundGroup || !entry.node) {
      continue
    }
    const parent = parentOf(entry.node)
    if (!parent || !work.has(parent) || entry.deps.includes(parent)) {
      continue
    }
    entry.deps.push(parent)
  }

  // Fan-out/fan-in closure: a dependent of the coordinator hangs off every visible child.
  for (const [parentId, visibleIds] of visibleChildrenByParent) {
    if (visibleIds.length === 0) {
      continue
    }
    const visibleSet = new Set(visibleIds)
    for (const entry of work.values()) {
      if (entry.id === parentId || visibleSet.has(entry.id) || !entry.deps.includes(parentId)) {
        continue
      }
      const rewritten = new Set(entry.deps.filter((dep) => dep !== parentId))
      for (const visibleId of visibleIds) {
        rewritten.add(visibleId)
      }
      entry.deps = [...rewritten]
    }
  }

  for (const entry of work.values()) {
    const unique = new Set(entry.deps.filter((dep) => dep !== entry.id && work.has(dep)))
    entry.deps = [...unique].sort(compareIds)
  }

  const ids = [...work.keys()].sort(compareIds)
  const rank = new Map<string, number>()
  const visiting = new Set<string>()
  const computeRank = (id: string): number => {
    const cached = rank.get(id)
    if (cached !== undefined) {
      return cached
    }
    if (visiting.has(id)) {
      return 0
    }
    visiting.add(id)
    let value = 0
    for (const dep of work.get(id)!.deps) {
      value = Math.max(value, computeRank(dep) + 1)
    }
    visiting.delete(id)
    rank.set(id, value)
    return value
  }
  for (const id of ids) {
    computeRank(id)
  }

  const maxRank = ids.reduce((max, id) => Math.max(max, rank.get(id)!), 0)
  const columns: string[][] = Array.from({ length: maxRank + 1 }, () => [])
  for (const id of ids) {
    columns[rank.get(id)!].push(id)
  }
  columns[0].sort(compareIds)

  const orderIndex = new Map<number, Map<string, number>>()
  orderIndex.set(0, indexMap(columns[0]))
  for (let r = 1; r <= maxRank; r++) {
    const barycenter = new Map<string, number>()
    for (const id of columns[r]) {
      let sum = 0
      let count = 0
      for (const dep of work.get(id)!.deps) {
        const depRank = rank.get(dep)
        // Only the immediately preceding column contributes; skip-rank edges
        // must not perturb the ordering (blueprint §3.2(4) "上一列").
        if (depRank !== r - 1) {
          continue
        }
        const position = orderIndex.get(depRank)?.get(dep)
        if (position === undefined) {
          continue
        }
        const length = columns[depRank].length
        sum += length > 1 ? position / (length - 1) : 0
        count++
      }
      barycenter.set(id, count === 0 ? Infinity : sum / count)
    }
    columns[r].sort((a, b) => {
      const ba = barycenter.get(a)!
      const bb = barycenter.get(b)!
      if (ba === bb) {
        return compareIds(a, b)
      }
      if (ba === Infinity) {
        return 1
      }
      if (bb === Infinity) {
        return -1
      }
      return ba - bb
    })
    orderIndex.set(r, indexMap(columns[r]))
  }

  const isExpanded = (entry: WorkNode): boolean =>
    !entry.isCompoundGroup && expandedAddrs.has(entry.id)

  const rankW: number[] = []
  for (let r = 0; r <= maxRank; r++) {
    rankW.push(
      columns[r].some((id) => isExpanded(work.get(id)!)) ? CARD_EXPANDED_W : CARD_COLLAPSED_W
    )
  }

  const rankX: number[] = [PADDING_LEFT]
  for (let r = 1; r <= maxRank; r++) {
    rankX.push(rankX[r - 1] + rankW[r - 1] + RANK_GAP_X)
  }

  const cardWidth = (entry: WorkNode): number =>
    isExpanded(entry) ? CARD_EXPANDED_W : CARD_COLLAPSED_W
  const cardHeight = (entry: WorkNode): number =>
    isExpanded(entry) ? CARD_EXPANDED_H : CARD_COLLAPSED_H

  const columnHeights = columns.map(
    (column) =>
      column.reduce((total, id) => total + cardHeight(work.get(id)!), 0) +
      Math.max(0, column.length - 1) * NODE_GAP_Y
  )
  const maxColumnHeight = Math.max(600, ...columnHeights)
  const spineY = PADDING_TOP + maxColumnHeight / 2

  const layoutNodes: DagLayoutNode[] = []
  for (let r = 0; r <= maxRank; r++) {
    let y = spineY - columnHeights[r] / 2
    for (const id of columns[r]) {
      const entry = work.get(id)!
      const height = cardHeight(entry)
      layoutNodes.push({
        id,
        node: entry.node,
        label: entry.label,
        modulePrefix: entry.modulePrefix,
        kind: entry.kind,
        status: entry.status,
        epoch: entry.epoch,
        deps: [...entry.deps],
        isCompoundGroup: entry.isCompoundGroup,
        groupedNodes: entry.groupedNodes,
        x: rankX[r],
        y,
        w: cardWidth(entry),
        h: height,
        rank: r
      })
      y += height + NODE_GAP_Y
    }
  }
  layoutNodes.sort((a, b) => a.rank - b.rank || a.y - b.y || compareIds(a.id, b.id))

  const boxes = new Map<string, DagLayoutNode>()
  for (const box of layoutNodes) {
    boxes.set(box.id, box)
  }

  const edges: DagLayoutEdge[] = []
  for (const target of layoutNodes) {
    for (const sourceId of target.deps) {
      const source = boxes.get(sourceId)
      if (!source) {
        continue
      }
      const sx = source.x + source.w
      const sy = source.y + PORT_OFFSET_Y
      const tx = target.x
      const ty = target.y + PORT_OFFSET_Y
      const dx = Math.max(48, (tx - sx) * 0.5)
      edges.push({
        key: `${source.id}->${target.id}`,
        sourceId: source.id,
        targetId: target.id,
        sourceStatus: source.status,
        targetStatus: target.status,
        path: `M ${sx} ${sy} C ${sx + dx} ${sy}, ${tx - dx} ${ty}, ${tx} ${ty}`,
        sx,
        sy,
        tx,
        ty
      })
    }
  }
  edges.sort((a, b) => compareIds(a.key, b.key))

  const rankGuides: DagRankGuide[] = []
  for (let r = 0; r <= maxRank; r++) {
    rankGuides.push({ rank: r, x: rankX[r], w: rankW[r] })
  }

  let maxRight = 0
  let maxBottom = 0
  for (const box of layoutNodes) {
    maxRight = Math.max(maxRight, box.x + box.w)
    maxBottom = Math.max(maxBottom, box.y + box.h)
  }

  return {
    nodes: layoutNodes,
    boxes,
    edges,
    rankGuides,
    worldWidth: maxRight + PADDING_LEFT,
    worldHeight: maxBottom + PADDING_TOP,
    collapsedGroupCount
  }
}

export function buildDagGeometryKey(
  nodes: NodeRunSummary[],
  expandedAddrs: ReadonlySet<string> = new Set<string>(),
  unfoldSucceededGroups = false
): string {
  const byId = buildIndex(nodes)
  const entries = [...byId.values()]
    .map((n) => ({ n, id: nodeId(n) }))
    .sort((a, b) => compareIds(a.id, b.id))
    .map(({ n, id }) => {
      const base = bracketBase(id)
      const dynamic = Boolean(n.parent_dynamic_addr) || Boolean(base && byId.has(base))
      return {
        id,
        kind: n.kind,
        parent: n.parent_dynamic_addr ?? '',
        deps: [...new Set(n.depends_on ?? [])].sort(compareIds),
        expanded: expandedAddrs.has(id),
        dynamic,
        foldEligible: dynamic && n.status === 'SUCCEEDED'
      }
    })

  return JSON.stringify({ version: 'dag-geom-v1', unfoldSucceededGroups, nodes: entries })
}

export function computeCausalSubgraph(
  nodes: DagLayoutNode[],
  focusId?: string
): { connectedNodeIds: Set<string>; connectedEdgeKeys: Set<string> } {
  const connectedNodeIds = new Set<string>()
  const connectedEdgeKeys = new Set<string>()
  if (!focusId) {
    return { connectedNodeIds, connectedEdgeKeys }
  }

  const byId = new Map<string, DagLayoutNode>()
  for (const n of nodes) {
    byId.set(n.id, n)
  }
  if (!byId.has(focusId)) {
    return { connectedNodeIds, connectedEdgeKeys }
  }

  const depsById = new Map<string, string[]>()
  const dependentsById = new Map<string, string[]>()
  for (const n of nodes) {
    const deps: string[] = []
    for (const dep of n.deps) {
      if (!byId.has(dep)) {
        continue
      }
      deps.push(dep)
      const bucket = dependentsById.get(dep) ?? []
      bucket.push(n.id)
      dependentsById.set(dep, bucket)
    }
    depsById.set(n.id, deps)
  }

  const upward = [focusId]
  while (upward.length > 0) {
    const id = upward.pop()!
    if (connectedNodeIds.has(id)) {
      continue
    }
    connectedNodeIds.add(id)
    for (const dep of depsById.get(id) ?? []) {
      if (!connectedNodeIds.has(dep)) {
        upward.push(dep)
      }
    }
  }

  // Downstream visitation is tracked independently of the highlighted set so a
  // back-edge node already reached by the ancestor walk still expands its own
  // dependents (cycle tolerance).
  const downVisited = new Set<string>([focusId])
  const downward = [focusId]
  while (downward.length > 0) {
    const id = downward.pop()!
    for (const dependent of dependentsById.get(id) ?? []) {
      if (downVisited.has(dependent)) {
        continue
      }
      downVisited.add(dependent)
      connectedNodeIds.add(dependent)
      downward.push(dependent)
    }
  }

  for (const n of nodes) {
    if (!connectedNodeIds.has(n.id)) {
      continue
    }
    for (const dep of depsById.get(n.id) ?? []) {
      if (connectedNodeIds.has(dep)) {
        connectedEdgeKeys.add(`${dep}->${n.id}`)
      }
    }
  }

  return { connectedNodeIds, connectedEdgeKeys }
}
