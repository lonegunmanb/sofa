import { describe, expect, it } from 'vitest'
import type { TopologyEdge, TopologyNode } from '../api/types'
import { layoutDag } from './dagLayout'

const nodes = (...ids: string[]): TopologyNode[] =>
  ids.map((task_id) => ({ task_id, planned: false, status: 'RUNNING' }))
const logical = (from: string, to: string): TopologyEdge => ({ from, to, edge_kind: 'logical' })
const scheduling = (from: string, to: string): TopologyEdge =>
  ({ from, to, edge_kind: 'scheduling', condition: 'on_ready' })

type CubicTuple = [number, number, number, number, number, number, number, number]

const parseCubic = (path: string): CubicTuple | null => {
  if (!path.startsWith('M ') || !path.includes(' C ')) return null
  const numbers = [...path.matchAll(/-?(?:[0-9]+(?:[.][0-9]*)?|[.][0-9]+)/g)].map(([value]) => Number(value))
  if (numbers.length !== 8 || !numbers.every(Number.isFinite)) return null
  return numbers as CubicTuple
}

const cubicPath = (path: string): CubicTuple => {
  const parsed = parseCubic(path)
  expect(parsed, path).not.toBeNull()
  return parsed!
}

const pointOnCubic = (cubic: CubicTuple, t: number): [number, number] => {
  const inverse = 1 - t
  const [x0, y0, x1, y1, x2, y2, x3, y3] = cubic
  return [
    inverse * inverse * inverse * x0 + 3 * t * inverse * inverse * x1
      + 3 * t * t * inverse * x2 + t * t * t * x3,
    inverse * inverse * inverse * y0 + 3 * t * inverse * inverse * y1
      + 3 * t * t * inverse * y2 + t * t * t * y3,
  ]
}

describe('layoutDag', () => {
  it('returns the frozen empty layout for an empty graph', () => {
    expect(layoutDag([], [])).toEqual({ nodes: [], edges: [], width: 0, height: 0, hasCycle: false })
  })

  it('filters dangling edges in both directions and self loops before layering', () => {
    const graph = layoutDag(nodes('a', 'b', 'c'), [
      logical('a', 'missing'), logical('missing', 'c'), logical('c', 'c'), scheduling('a', 'b'),
    ])
    expect(graph.hasCycle).toBe(false)
    expect(graph.nodes.map(({ node, layer }) => [node.task_id, layer])).toEqual([['a', 0], ['c', 0], ['b', 1]])
    expect(graph.edges.map(({ from, to }) => [from, to])).toEqual([['a', 'b']])
  })

  it('uses strict endpoint tuples and keeps the scheduling condition in either input order', () => {
    const graphNodes = nodes('a', 'b:c', 'a:b', 'c')
    const edges = [logical('a', 'b:c'), scheduling('a', 'b:c'), logical('a:b', 'c')]
    for (const input of [edges, [...edges].reverse()]) {
      const { edges: placed } = layoutDag(graphNodes, input)
      expect(placed.map(({ from, to, edgeKind, condition }) => [from, to, edgeKind, condition])).toEqual([
        ['a', 'b:c', 'scheduling', 'on_ready'], ['a:b', 'c', 'logical', undefined],
      ])
    }
  })

  it('breaks a cycle once, retaining the deepest entry predecessor and bounding the arched back edge', () => {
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

  it('orders rows by predecessors and returns identical positions and paths for permuted input', () => {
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

  it('assigns unique ids to distinct endpoint tuples whose arrow-joined text collides', () => {
    const graph = layoutDag(nodes('a', 'b->c', 'a->b', 'c'), [
      logical('a', 'b->c'), logical('a->b', 'c'),
    ])
    expect(graph.edges).toHaveLength(2)
    expect(new Set(graph.edges.map(({ id }) => id)).size).toBe(2)
    expect(graph.edges.map(({ id, from, to }) => ({ id, from, to }))).toEqual([
      { id: JSON.stringify(['a', 'b->c']), from: 'a', to: 'b->c' },
      { id: JSON.stringify(['a->b', 'c']), from: 'a->b', to: 'c' },
    ])
  })

  it('routes a back edge around every non-endpoint card with in-bounds controls and label', () => {
    const graph = layoutDag(
      ['0', 'a', 'b', 'c'].map((task_id) => ({ task_id, status: 'PLANNED', planned: true })),
      [logical('a', 'b'), logical('b', 'c'), logical('c', 'a')],
    )
    expect(graph.hasCycle).toBe(true)
    const back = graph.edges.find(({ from, to }) => from === 'c' && to === 'a')
    expect(back).toBeDefined()
    expect(back!.isBackEdge).toBe(true)
    const cubic = cubicPath(back!.path)
    const inBounds = (x: number, y: number) => x >= 0 && y >= 0 && x <= graph.width && y <= graph.height
    for (const [x, y] of [
      [cubic[0], cubic[1]], [cubic[2], cubic[3]], [cubic[4], cubic[5]], [cubic[6], cubic[7]],
      [back!.labelX, back!.labelY],
    ]) {
      expect(Number.isFinite(x) && Number.isFinite(y)).toBe(true)
      expect(inBounds(x, y)).toBe(true)
    }
    const obstacles = graph.nodes.filter(({ node }) => node.task_id !== 'a' && node.task_id !== 'c')
    for (let step = 1; step < 1000; step += 1) {
      const t = step / 1000
      const [x, y] = pointOnCubic(cubic, t)
      for (const card of obstacles) {
        const inside = x > card.x && x < card.x + card.width && y > card.y && y < card.y + card.height
        expect(inside, `c->a crosses ${card.node.task_id} at t=${t} (${x}, ${y})`).toBe(false)
      }
    }
  })

  it('lays out 512 nodes and 28,672 edges without spread limits and bounds every point', () => {
    const roots = Array.from({ length: 64 }, (_, index) => ({
      task_id: `root-${index.toString().padStart(2, '0')}`, status: 'SUCCEEDED', planned: false,
    }))
    const dependents = Array.from({ length: 448 }, (_, index) => ({
      task_id: `dep-${index.toString().padStart(3, '0')}`, status: 'WAITING_DEPS', planned: false,
    }))
    const edges = dependents.flatMap((dependent) => roots.map((root): TopologyEdge => ({
      from: root.task_id, to: dependent.task_id, edge_kind: 'scheduling', condition: 'on_succeeded',
    })))
    const graph = layoutDag([...roots, ...dependents], edges)
    expect(graph.nodes).toHaveLength(512)
    expect(graph.edges).toHaveLength(28672)
    expect(graph.hasCycle).toBe(false)
    expect(Number.isFinite(graph.width) && graph.width > 0).toBe(true)
    expect(Number.isFinite(graph.height) && graph.height > 0).toBe(true)
    const inBounds = (x: number, y: number) => x >= 0 && y >= 0 && x <= graph.width && y <= graph.height
    const violations: string[] = []
    const record = (message: string) => {
      if (violations.length < 10) violations.push(message)
    }
    for (const card of graph.nodes) {
      if (!inBounds(card.x, card.y) || !inBounds(card.x + card.width, card.y + card.height)) {
        record(`node ${card.node.task_id}`)
      }
    }
    for (const edge of graph.edges) {
      const cubic = parseCubic(edge.path)
      if (cubic === null) {
        record(`${edge.id} invalid path`)
        continue
      }
      for (let index = 0; index < cubic.length; index += 2) {
        if (!inBounds(cubic[index], cubic[index + 1])) record(`${edge.id} point ${index / 2}`)
      }
      if (!inBounds(edge.labelX, edge.labelY)) record(`${edge.id} label`)
    }
    expect(violations).toEqual([])
  })
})
