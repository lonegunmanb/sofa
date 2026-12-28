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

export function layoutDag(
  _nodes: readonly TopologyNode[],
  _edges: readonly TopologyEdge[],
  _options?: { nodeWidth?: number; nodeHeight?: number; colGap?: number; rowGap?: number; padding?: number },
): DagLayoutResult {
  return { nodes: [], edges: [], width: 0, height: 0, hasCycle: false }
}
