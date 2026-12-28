import { describe, expect, it } from 'vitest'
import type { TopologyEdge, TopologyNode } from '../api/types'
import { layoutDag } from './dagLayout'

const nodes = (...ids: string[]): TopologyNode[] =>
  ids.map((task_id) => ({ task_id, planned: false, status: 'RUNNING' }))
const logical = (from: string, to: string): TopologyEdge => ({ from, to, edge_kind: 'logical' })
const scheduling = (from: string, to: string): TopologyEdge =>
  ({ from, to, edge_kind: 'scheduling', condition: 'on_ready' })

describe('layoutDag', () => {
  it('returns the frozen empty layout for an empty graph', () => {
    expect(layoutDag([], [])).toEqual({ nodes: [], edges: [], width: 0, height: 0, hasCycle: false })
  })

  it.skip('filters dangling edges in both directions and self loops before layering', () => {
    const graph = layoutDag(nodes('a', 'b', 'c'), [
      logical('a', 'missing'), logical('missing', 'c'), logical('c', 'c'), scheduling('a', 'b'),
    ])
    expect(graph.hasCycle).toBe(false)
    expect(graph.nodes.map(({ node, layer }) => [node.task_id, layer])).toEqual([['a', 0], ['c', 0], ['b', 1]])
    expect(graph.edges.map(({ from, to }) => [from, to])).toEqual([['a', 'b']])
  })

  it.skip('uses strict endpoint tuples and keeps the scheduling condition in either input order', () => {
    const graphNodes = nodes('a', 'b:c', 'a:b', 'c')
    const edges = [logical('a', 'b:c'), scheduling('a', 'b:c'), logical('a:b', 'c')]
    for (const input of [edges, [...edges].reverse()]) {
      const { edges: placed } = layoutDag(graphNodes, input)
      expect(placed.map(({ from, to, edgeKind, condition }) => [from, to, edgeKind, condition])).toEqual([
        ['a', 'b:c', 'scheduling', 'on_ready'], ['a:b', 'c', 'logical', undefined],
      ])
    }
  })

  it.skip('breaks a cycle once, retaining the deepest entry predecessor and bounding the arched back edge', () => {
    const graph = layoutDag(nodes('x', 'a', 'b', 'c', 'v', 'y', 'z'), [
      scheduling('x', 'a'), scheduling('v', 'y'), scheduling('y', 'a'),
      logical('a', 'b'), logical('b', 'c'), logical('c', 'a'), scheduling('c', 'z'),
    ], { padding: 0, nodeWidth: 120, nodeHeight: 60, colGap: 45, rowGap: 16 })
    expect(graph.hasCycle).toBe(true)
    expect(graph.nodes.map(({ node, layer }) => [node.task_id, layer])).toEqual([
      ['v', 0], ['x', 0], ['y', 1], ['a', 2], ['b', 3], ['c', 4], ['z', 5],
    ])
    expect(graph.edges.filter((edge) => edge.isBackEdge).map(({ from, to }) => [from, to])).toEqual([['c', 'a']])
    expect(graph.edges).toHaveLength(7)
    expect(Number.isFinite(graph.width) && Number.isFinite(graph.height)).toBe(true)
    const pointInBounds = (x: number, y: number) => {
      expect(x).toBeGreaterThanOrEqual(0)
      expect(y).toBeGreaterThanOrEqual(0)
      expect(x).toBeLessThanOrEqual(graph.width)
      expect(y).toBeLessThanOrEqual(graph.height)
    }
    for (const { x, y, width, height } of graph.nodes) {
      expect([width, height]).toEqual([120, 60])
      pointInBounds(x, y)
      pointInBounds(x + width, y + height)
    }
    const back = graph.edges.find((edge) => edge.isBackEdge)!
    pointInBounds(back.labelX, back.labelY)
    const segments = Array.from(back.path.matchAll(/([a-z])([^a-z]*)/gi), ([, command, raw]) => ({
      command, coordinates: [...raw.matchAll(/-?(?:[0-9]+(?:[.][0-9]*)?|[.][0-9]+)/g)].map(([value]) => Number(value)),
    }))
    expect(segments.map(({ command }) => command.toUpperCase())).toEqual(['M', 'C'])
    const [move, curve] = segments
    expect(move.coordinates).toHaveLength(2)
    expect(curve.coordinates).toHaveLength(6)
    const [startX, startY] = move.coordinates
    pointInBounds(startX, startY)
    const relative = curve.command === 'c'
    const points = [0, 2, 4].map((i) => [
      curve.coordinates[i] + (relative ? startX : 0), curve.coordinates[i + 1] + (relative ? startY : 0),
    ])
    for (const [x, y] of points) pointInBounds(x, y)
    const cycleCards = graph.nodes.filter(({ node }) => ['a', 'b', 'c'].includes(node.task_id))
    const top = Math.min(...cycleCards.map(({ y }) => y))
    const bottom = Math.max(...cycleCards.map(({ y, height }) => y + height))
    const controls = points.slice(0, 2)
    expect(controls.every(([, y]) => y < top) || controls.every(([, y]) => y > bottom)).toBe(true)
  })

  it.skip('orders rows by predecessors and returns identical positions and paths for permuted input', () => {
    const graphNodes = nodes('b', 'a', 'd', 'c', 'e')
    const edges = [logical('b', 'c'), logical('a', 'd'), scheduling('d', 'e'), scheduling('c', 'e')]
    const graph = layoutDag(graphNodes, edges)
    expect(graph.hasCycle).toBe(false)
    expect(graph.nodes.map(({ node, layer, row }) => [node.task_id, layer, row])).toEqual([
      ['a', 0, 0], ['b', 0, 1], ['d', 1, 0], ['c', 1, 1], ['e', 2, 0],
    ])
    expect(graph.edges.map(({ from, to }) => [from, to])).toEqual([
      ['a', 'd'], ['b', 'c'], ['c', 'e'], ['d', 'e'],
    ])
    for (const edge of graph.edges) {
      expect(edge.isBackEdge).toBe(false)
      expect(edge.path).toMatch(/[Cc]/)
    }
    expect(layoutDag([...graphNodes].reverse(), [...edges].reverse())).toEqual(graph)
  })
})
