import type { TopologyEdge, TopologyNode } from '../api/types'

export interface PositionedNode {
  node: TopologyNode
  x: number
  y: number
  width: number
  height: number
  layer: number
  row: number
}

export interface PositionedEdge {
  id: string
  from: string
  to: string
  edgeKind: 'scheduling' | 'logical'
  condition?: string
  path: string
  labelX: number
  labelY: number
  isBackEdge: boolean
}

export interface DagLayoutResult {
  nodes: PositionedNode[]
  edges: PositionedEdge[]
  width: number
  height: number
  hasCycle: boolean
}

export interface DagLayoutOptions {
  nodeWidth?: number
  nodeHeight?: number
  colGap?: number
  rowGap?: number
  padding?: number
}

const DEFAULT_LAYOUT = {
  nodeWidth: 240,
  nodeHeight: 112,
  colGap: 84,
  rowGap: 28,
  padding: 40,
} as const

interface NormalizedEdge {
  id: string
  from: string
  to: string
  edgeKind: 'scheduling' | 'logical'
  condition?: string
}

type ArchSide = 'above' | 'below'

interface BackEdgePorts {
  startX: number
  startY: number
  endX: number
  endY: number
  firstControlX: number
  secondControlX: number
}

interface ArchBoundsContext {
  nodesByLayer: ReadonlyMap<number, PositionedNode[]>
  minTop: number
  maxBottom: number
  padding: number
  stepX: number
  nodeWidth: number
  archBase: number
  archStep: number
}

interface BackEdgeBuild {
  geometry: EdgeGeometry
  side: ArchSide
}

const ARCH_BISECTION_STEPS = 40
const BACK_EDGE_CLEARANCE = 16

function compareText(left: string, right: string): number {
  return left < right ? -1 : left > right ? 1 : 0
}

function snap(value: number): number {
  if (!Number.isFinite(value)) return 0
  const rounded = Math.round(value * 1000) / 1000
  return Object.is(rounded, -0) ? 0 : rounded
}

function formatCoord(value: number): string {
  return String(snap(value))
}

function cubicValue(first: number, second: number, third: number, fourth: number, t: number): number {
  const inverse = 1 - t
  return inverse * inverse * inverse * first
    + 3 * t * inverse * inverse * second
    + 3 * t * t * inverse * third
    + t * t * t * fourth
}

function preferEdge(existing: NormalizedEdge, candidate: NormalizedEdge): NormalizedEdge {
  const existingScheduling = existing.edgeKind === 'scheduling'
  const candidateScheduling = candidate.edgeKind === 'scheduling'
  if (existingScheduling !== candidateScheduling) {
    return candidateScheduling ? candidate : existing
  }
  const existingCondition = existing.condition ?? ''
  const candidateCondition = candidate.condition ?? ''
  return candidateCondition < existingCondition ? candidate : existing
}

function normalizeEdges(
  nodes: readonly TopologyNode[],
  edges: readonly TopologyEdge[],
): NormalizedEdge[] {
  const known = new Set(nodes.map((node) => node.task_id))
  const byPair = new Map<string, NormalizedEdge>()
  for (const edge of edges) {
    if (edge === null || typeof edge !== 'object') continue
    if (typeof edge.from !== 'string' || typeof edge.to !== 'string') continue
    if (edge.from === edge.to) continue
    if (!known.has(edge.from) || !known.has(edge.to)) continue
    const key = JSON.stringify([edge.from, edge.to])
    const candidate: NormalizedEdge = {
      id: key,
      from: edge.from,
      to: edge.to,
      edgeKind: edge.edge_kind === 'scheduling' ? 'scheduling' : 'logical',
      ...(edge.condition !== undefined ? { condition: edge.condition } : {}),
    }
    const existing = byPair.get(key)
    byPair.set(key, existing === undefined ? candidate : preferEdge(existing, candidate))
  }
  return [...byPair.values()].sort((left, right) =>
    compareText(left.from, right.from) || compareText(left.to, right.to))
}

interface EdgeGeometry {
  edge: NormalizedEdge
  isBackEdge: boolean
  startX: number
  startY: number
  endX: number
  endY: number
  firstControlX: number
  firstControlY: number
  secondControlX: number
  secondControlY: number
  labelX: number
  labelY: number
}

function midpoint(first: number, second: number): number {
  return (first + second) / 2
}

function cubicDerivative(
  first: number,
  second: number,
  third: number,
  fourth: number,
  t: number,
): number {
  const inverse = 1 - t
  return 3 * (
    inverse * inverse * (second - first)
    + 2 * t * inverse * (third - second)
    + t * t * (fourth - third)
  )
}

function backEdgePeakT(
  startX: number,
  firstControlX: number,
  secondControlX: number,
  endX: number,
): number {
  const atStart = cubicDerivative(startX, firstControlX, secondControlX, endX, 0)
  if (!(atStart > 0)) return 0
  const atHalf = cubicDerivative(startX, firstControlX, secondControlX, endX, 0.5)
  if (!(atHalf < 0)) return 0.5
  let low = 0
  let high = 0.5
  for (let step = 0; step < ARCH_BISECTION_STEPS; step += 1) {
    const middle = (low + high) / 2
    if (cubicDerivative(startX, firstControlX, secondControlX, endX, middle) > 0) low = middle
    else high = middle
  }
  return (low + high) / 2
}

function decreasingBranchTForX(
  targetX: number,
  startX: number,
  firstControlX: number,
  secondControlX: number,
  endX: number,
  lowerT: number,
): number {
  if (targetX <= endX) return 1
  if (
    targetX >= startX
    && cubicDerivative(startX, firstControlX, secondControlX, endX, 0) <= 0
  ) {
    return 0
  }
  let low = lowerT
  let high = 1
  for (let step = 0; step < ARCH_BISECTION_STEPS; step += 1) {
    const middle = (low + high) / 2
    const x = cubicValue(startX, firstControlX, secondControlX, endX, middle)
    if (x > targetX) low = middle
    else high = middle
  }
  return (low + high) / 2
}

function archLimitAt(limitY: number, startY: number, endY: number, t: number): number {
  const inverse = 1 - t
  const weight = 3 * t * inverse
  const base = startY * inverse * inverse * inverse + endY * t * t * t
  if (weight <= 0) {
    if (limitY === base) return 0
    return limitY > base ? Number.POSITIVE_INFINITY : Number.NEGATIVE_INFINITY
  }
  return (limitY - base) / weight
}

function archLimitRange(
  limitY: number,
  startY: number,
  endY: number,
  tStart: number,
  tEnd: number,
): { min: number; max: number } {
  const delta = endY - startY
  const offset = limitY - startY
  const numerator = (t: number): number =>
    delta * t * t * t * t - 2 * delta * t * t * t + 2 * offset * t - offset
  const derivative = (t: number): number => 2 * (delta * t * t * (2 * t - 3) + offset)
  const candidates: number[] = [tStart, tEnd]
  const collectRoot = (a: number, b: number, atA: number, atB: number): void => {
    if (atA === 0) candidates.push(a)
    if (atB === 0) candidates.push(b)
    if (atA * atB >= 0) return
    let low = a
    let high = b
    const lowNegative = atA < 0
    for (let step = 0; step < ARCH_BISECTION_STEPS; step += 1) {
      const middle = (low + high) / 2
      const value = numerator(middle)
      if (value === 0) {
        low = middle
        high = middle
        break
      }
      if ((value < 0) === lowNegative) low = middle
      else high = middle
    }
    candidates.push((low + high) / 2)
  }
  const atStart = numerator(tStart)
  const atEnd = numerator(tEnd)
  const derivativeAtStart = derivative(tStart)
  const derivativeAtEnd = derivative(tEnd)
  if (derivativeAtStart * derivativeAtEnd >= 0) {
    collectRoot(tStart, tEnd, atStart, atEnd)
  } else {
    let low = tStart
    let high = tEnd
    const lowPositive = derivativeAtStart > 0
    for (let step = 0; step < ARCH_BISECTION_STEPS; step += 1) {
      const middle = (low + high) / 2
      const value = derivative(middle)
      if (value === 0) {
        low = middle
        high = middle
        break
      }
      if ((value > 0) === lowPositive) low = middle
      else high = middle
    }
    const split = (low + high) / 2
    candidates.push(split)
    const atSplit = numerator(split)
    collectRoot(tStart, split, atStart, atSplit)
    collectRoot(split, tEnd, atSplit, atEnd)
  }
  let min = Number.POSITIVE_INFINITY
  let max = Number.NEGATIVE_INFINITY
  for (const t of candidates) {
    const value = archLimitAt(limitY, startY, endY, t)
    if (value < min) min = value
    if (value > max) max = value
  }
  return { min, max }
}

function computeBackEdgeArchY(
  ports: BackEdgePorts,
  fromLayer: number,
  toLayer: number,
  context: ArchBoundsContext,
): { above: number; below: number } {
  let above = context.minTop - context.archBase
  let below = context.maxBottom + context.archBase
  if (fromLayer <= toLayer) return { above, below }
  const { startX, startY, endX, endY, firstControlX, secondControlX } = ports
  let lowerT = backEdgePeakT(startX, firstControlX, secondControlX, endX)
  for (let layerIndex = fromLayer; layerIndex > toLayer; layerIndex -= 1) {
    const layerNodes = context.nodesByLayer.get(layerIndex)
    if (layerNodes === undefined || layerNodes.length === 0) continue
    let topCard: PositionedNode | undefined
    let bottomCard: PositionedNode | undefined
    for (const card of layerNodes) {
      if (topCard === undefined || card.y < topCard.y) topCard = card
      if (bottomCard === undefined || card.y + card.height > bottomCard.y + bottomCard.height) {
        bottomCard = card
      }
    }
    if (topCard === undefined || bottomCard === undefined) continue
    const layerStart = context.padding + layerIndex * context.stepX
    const layerEnd = layerStart + context.nodeWidth
    const tEnter = decreasingBranchTForX(
      layerEnd, startX, firstControlX, secondControlX, endX, lowerT,
    )
    const tExit = decreasingBranchTForX(
      layerStart, startX, firstControlX, secondControlX, endX, tEnter,
    )
    lowerT = tExit
    const aboveRange = archLimitRange(
      topCard.y - BACK_EDGE_CLEARANCE, startY, endY, tEnter, tExit,
    )
    if (aboveRange.min < above) above = aboveRange.min
    const belowRange = archLimitRange(
      bottomCard.y + bottomCard.height + BACK_EDGE_CLEARANCE, startY, endY, tEnter, tExit,
    )
    if (belowRange.max > below) below = belowRange.max
  }
  return { above, below }
}

function buildBackEdgeGeometry(
  edge: NormalizedEdge,
  fromNode: PositionedNode,
  toNode: PositionedNode,
  context: ArchBoundsContext,
  aboveCount: number,
  belowCount: number,
): BackEdgeBuild {
  const startX = fromNode.x + fromNode.width
  const startY = fromNode.y + fromNode.height / 2
  const endX = toNode.x + toNode.width
  const endY = toNode.y + toNode.height / 2
  const halfColumnGap = Math.max(0, context.stepX - context.nodeWidth) / 2
  const bulge = Math.min(Math.max(12, context.archStep / 2), halfColumnGap)
  const ports: BackEdgePorts = {
    startX,
    startY,
    endX,
    endY,
    firstControlX: startX + bulge,
    secondControlX: endX + bulge,
  }
  const { above, below } = computeBackEdgeArchY(
    ports, fromNode.layer, toNode.layer, context,
  )
  const aboveExtension = Number.isFinite(above)
    ? Math.max(0, context.minTop - above)
    : Number.POSITIVE_INFINITY
  const belowExtension = Number.isFinite(below)
    ? Math.max(0, below - context.maxBottom)
    : Number.POSITIVE_INFINITY
  let side: ArchSide
  if (aboveExtension < belowExtension) {
    side = 'above'
  } else if (belowExtension < aboveExtension) {
    side = 'below'
  } else {
    const endpointMidY = midpoint(startY, endY)
    const graphMidY = midpoint(context.minTop, context.maxBottom)
    side = endpointMidY <= graphMidY ? 'above' : 'below'
  }
  const baseArchY = side === 'above'
    ? (Number.isFinite(above) ? above : context.minTop - context.archBase)
    : (Number.isFinite(below) ? below : context.maxBottom + context.archBase)
  const stackedOffset = side === 'above' ? aboveCount * context.archStep : belowCount * context.archStep
  const archY = side === 'above' ? baseArchY - stackedOffset : baseArchY + stackedOffset
  return {
    side,
    geometry: {
      edge,
      isBackEdge: true,
      startX,
      startY,
      endX,
      endY,
      firstControlX: ports.firstControlX,
      firstControlY: archY,
      secondControlX: ports.secondControlX,
      secondControlY: archY,
      labelX: cubicValue(startX, ports.firstControlX, ports.secondControlX, endX, 0.5),
      labelY: cubicValue(startY, archY, archY, endY, 0.5),
    },
  }
}

export function layoutDag(
  nodes: readonly TopologyNode[],
  edges: readonly TopologyEdge[],
  options: DagLayoutOptions = {},
): DagLayoutResult {
  if (nodes.length === 0) {
    return { nodes: [], edges: [], width: 0, height: 0, hasCycle: false }
  }
  const nodeWidth = options.nodeWidth ?? DEFAULT_LAYOUT.nodeWidth
  const nodeHeight = options.nodeHeight ?? DEFAULT_LAYOUT.nodeHeight
  const colGap = options.colGap ?? DEFAULT_LAYOUT.colGap
  const rowGap = options.rowGap ?? DEFAULT_LAYOUT.rowGap
  const padding = Math.max(0, options.padding ?? DEFAULT_LAYOUT.padding)

  const uniqueNodes = new Map<string, TopologyNode>()
  for (const node of nodes) {
    if (node === null || typeof node !== 'object') continue
    if (typeof node.task_id !== 'string' || node.task_id === '') continue
    if (!uniqueNodes.has(node.task_id)) uniqueNodes.set(node.task_id, node)
  }
  const nodeIds = [...uniqueNodes.keys()].sort(compareText)
  if (nodeIds.length === 0) {
    return { nodes: [], edges: [], width: 0, height: 0, hasCycle: false }
  }

  const normalizedEdges = normalizeEdges([...uniqueNodes.values()], edges)
  const layer = new Map<string, number>()
  const outgoing = new Map<string, string[]>()
  const incoming = new Map<string, string[]>()
  const inDegree = new Map<string, number>()
  for (const id of nodeIds) {
    outgoing.set(id, [])
    incoming.set(id, [])
    inDegree.set(id, 0)
    layer.set(id, 0)
  }
  for (const edge of normalizedEdges) {
    outgoing.get(edge.from)?.push(edge.to)
    incoming.get(edge.to)?.push(edge.from)
    inDegree.set(edge.to, (inDegree.get(edge.to) ?? 0) + 1)
  }
  for (const list of outgoing.values()) list.sort(compareText)
  for (const list of incoming.values()) list.sort(compareText)

  const placed = new Set<string>()
  const ready: string[] = []
  const enqueueReady = (id: string): void => {
    let index = 0
    while (index < ready.length && compareText(ready[index], id) < 0) index += 1
    ready.splice(index, 0, id)
  }
  for (const id of nodeIds) {
    if ((inDegree.get(id) ?? 0) === 0) enqueueReady(id)
  }
  while (ready.length > 0) {
    const current = ready.shift()!
    placed.add(current)
    const currentLayer = layer.get(current) ?? 0
    for (const next of outgoing.get(current) ?? []) {
      if (placed.has(next)) continue
      layer.set(next, Math.max(layer.get(next) ?? 0, currentLayer + 1))
      const remaining = (inDegree.get(next) ?? 0) - 1
      inDegree.set(next, remaining)
      if (remaining === 0) enqueueReady(next)
    }
  }

  let hasCycle = false
  if (placed.size < nodeIds.length) {
    hasCycle = true
    while (placed.size < nodeIds.length) {
      let candidate: string | undefined
      let candidateDegree = Number.POSITIVE_INFINITY
      for (const id of nodeIds) {
        if (placed.has(id)) continue
        const degree = inDegree.get(id) ?? 0
        if (degree < candidateDegree) {
          candidateDegree = degree
          candidate = id
        }
      }
      if (candidate === undefined) break
      let nextLayer = 0
      for (const predecessor of incoming.get(candidate) ?? []) {
        if (!placed.has(predecessor)) continue
        nextLayer = Math.max(nextLayer, (layer.get(predecessor) ?? 0) + 1)
      }
      layer.set(candidate, nextLayer)
      placed.add(candidate)
      for (const next of outgoing.get(candidate) ?? []) {
        if (placed.has(next)) continue
        inDegree.set(next, (inDegree.get(next) ?? 0) - 1)
      }
    }
  }

  let maxLayer = 0
  for (const value of layer.values()) {
    if (value > maxLayer) maxLayer = value
  }
  const layers: string[][] = Array.from({ length: maxLayer + 1 }, () => [])
  for (const id of nodeIds) layers[layer.get(id) ?? 0].push(id)
  const row = new Map<string, number>()
  for (let index = 0; index < layers.length; index += 1) {
    const members = layers[index]
    if (index === 0) {
      members.sort(compareText)
    } else {
      const scores = new Map<string, number>()
      for (const id of members) {
        let sum = 0
        let count = 0
        for (const predecessor of incoming.get(id) ?? []) {
          if ((layer.get(predecessor) ?? 0) >= index) continue
          const predecessorRow = row.get(predecessor)
          if (predecessorRow === undefined) continue
          sum += predecessorRow
          count += 1
        }
        scores.set(id, count === 0 ? 0 : sum / count)
      }
      members.sort((left, right) => {
        const difference = (scores.get(left) ?? 0) - (scores.get(right) ?? 0)
        return difference !== 0 ? difference : compareText(left, right)
      })
    }
    members.forEach((id, memberIndex) => row.set(id, memberIndex))
  }

  const positionedNodes: PositionedNode[] = nodeIds.map((id) => {
    const nodeLayer = layer.get(id) ?? 0
    const nodeRow = row.get(id) ?? 0
    return {
      node: uniqueNodes.get(id)!,
      x: padding + nodeLayer * (nodeWidth + colGap),
      y: padding + nodeRow * (nodeHeight + rowGap),
      width: nodeWidth,
      height: nodeHeight,
      layer: nodeLayer,
      row: nodeRow,
    }
  }).sort((left, right) =>
    left.layer - right.layer ||
    left.row - right.row ||
    compareText(left.node.task_id, right.node.task_id))

  const positionedById = new Map<string, PositionedNode>()
  for (const positioned of positionedNodes) positionedById.set(positioned.node.task_id, positioned)

  const nodesByLayer = new Map<number, PositionedNode[]>()
  let minTop = Number.POSITIVE_INFINITY
  let maxBottom = Number.NEGATIVE_INFINITY
  for (const positioned of positionedNodes) {
    const layerNodes = nodesByLayer.get(positioned.layer)
    if (layerNodes === undefined) nodesByLayer.set(positioned.layer, [positioned])
    else layerNodes.push(positioned)
    if (positioned.y < minTop) minTop = positioned.y
    const bottom = positioned.y + positioned.height
    if (bottom > maxBottom) maxBottom = bottom
  }
  if (!Number.isFinite(minTop)) minTop = 0
  if (!Number.isFinite(maxBottom)) maxBottom = 0
  const archBase = Math.max(36, rowGap * 2)
  const archStep = Math.max(24, rowGap)
  const archContext: ArchBoundsContext = {
    nodesByLayer,
    minTop,
    maxBottom,
    padding,
    stepX: nodeWidth + colGap,
    nodeWidth,
    archBase,
    archStep,
  }
  let aboveBackEdgeCount = 0
  let belowBackEdgeCount = 0
  const geometries: EdgeGeometry[] = normalizedEdges.map((edge) => {
    const fromNode = positionedById.get(edge.from)!
    const toNode = positionedById.get(edge.to)!
    const isBackEdge = (layer.get(edge.from) ?? 0) >= (layer.get(edge.to) ?? 0)
    const startX = fromNode.x + fromNode.width
    const startY = fromNode.y + fromNode.height / 2
    const endX = toNode.x
    const endY = toNode.y + toNode.height / 2
    if (!isBackEdge) {
      const firstControlX = midpoint(startX, endX)
      const secondControlX = midpoint(startX, endX)
      return {
        edge,
        isBackEdge,
        startX,
        startY,
        endX,
        endY,
        firstControlX,
        firstControlY: startY,
        secondControlX,
        secondControlY: endY,
        labelX: midpoint(startX, endX),
        labelY: midpoint(startY, endY),
      }
    }
    const built = buildBackEdgeGeometry(
      edge, fromNode, toNode, archContext, aboveBackEdgeCount, belowBackEdgeCount,
    )
    if (built.side === 'above') aboveBackEdgeCount += 1
    else belowBackEdgeCount += 1
    return built.geometry
  })

  let minX = Number.POSITIVE_INFINITY
  let minY = Number.POSITIVE_INFINITY
  let maxX = Number.NEGATIVE_INFINITY
  let maxY = Number.NEGATIVE_INFINITY
  const includePoint = (x: number, y: number): void => {
    if (!Number.isFinite(x) || !Number.isFinite(y)) return
    if (x < minX) minX = x
    if (x > maxX) maxX = x
    if (y < minY) minY = y
    if (y > maxY) maxY = y
  }
  for (const positioned of positionedNodes) {
    includePoint(positioned.x, positioned.y)
    includePoint(positioned.x + positioned.width, positioned.y + positioned.height)
  }
  for (const geometry of geometries) {
    includePoint(geometry.startX, geometry.startY)
    includePoint(geometry.endX, geometry.endY)
    includePoint(geometry.firstControlX, geometry.firstControlY)
    includePoint(geometry.secondControlX, geometry.secondControlY)
    includePoint(geometry.labelX, geometry.labelY)
  }
  if (!Number.isFinite(minX)) minX = 0
  if (!Number.isFinite(minY)) minY = 0
  if (!Number.isFinite(maxX)) maxX = 0
  if (!Number.isFinite(maxY)) maxY = 0
  const offsetX = minX < 0 ? -minX : 0
  const offsetY = minY < 0 ? -minY : 0

  const shiftedNodes: PositionedNode[] = positionedNodes.map((positioned) => ({
    ...positioned,
    x: snap(positioned.x + offsetX),
    y: snap(positioned.y + offsetY),
  }))
  const positionedEdges: PositionedEdge[] = geometries.map((geometry) => {
    const startX = snap(geometry.startX + offsetX)
    const startY = snap(geometry.startY + offsetY)
    const endX = snap(geometry.endX + offsetX)
    const endY = snap(geometry.endY + offsetY)
    const firstControlX = snap(geometry.firstControlX + offsetX)
    const firstControlY = snap(geometry.firstControlY + offsetY)
    const secondControlX = snap(geometry.secondControlX + offsetX)
    const secondControlY = snap(geometry.secondControlY + offsetY)
    const labelX = snap(geometry.labelX + offsetX)
    const labelY = snap(geometry.labelY + offsetY)
    const path = `M ${formatCoord(startX)} ${formatCoord(startY)} C ${formatCoord(firstControlX)} ${formatCoord(firstControlY)} ${formatCoord(secondControlX)} ${formatCoord(secondControlY)} ${formatCoord(endX)} ${formatCoord(endY)}`
    return {
      id: geometry.edge.id,
      from: geometry.edge.from,
      to: geometry.edge.to,
      edgeKind: geometry.edge.edgeKind,
      ...(geometry.edge.condition !== undefined ? { condition: geometry.edge.condition } : {}),
      path,
      labelX,
      labelY,
      isBackEdge: geometry.isBackEdge,
    }
  })

  const shiftedMaxX = snap(maxX + offsetX)
  const shiftedMaxY = snap(maxY + offsetY)
  const width = Math.max(shiftedMaxX, snap(shiftedMaxX + padding))
  const height = Math.max(shiftedMaxY, snap(shiftedMaxY + padding))

  return {
    nodes: shiftedNodes,
    edges: positionedEdges,
    width: snap(width),
    height: snap(height),
    hasCycle,
  }
}
