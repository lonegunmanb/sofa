import { describe, it, expect } from 'vitest'
import type { NodeRunSummary } from '../api/types'
import dagLayoutSource from './dagLayout.ts?raw'
import {
  buildDagLayout,
  buildDagGeometryKey,
  computeCausalSubgraph,
  CARD_COLLAPSED_W,
  CARD_COLLAPSED_H,
  CARD_EXPANDED_W,
  CARD_EXPANDED_H,
  PORT_OFFSET_Y,
  RANK_GAP_X,
  NODE_GAP_Y,
  PADDING_LEFT,
  PADDING_TOP,
  COMPOUND_THRESHOLD
} from './dagLayout'

function node(id: string, overrides: Partial<NodeRunSummary> = {}): NodeRunSummary {
  return {
    address: id,
    canonical_address: id,
    kind: 'worker',
    status: 'SUCCEEDED',
    current_epoch: 1,
    ...overrides
  }
}

const PARENT = 'dynamic_worker.fanout'
const MERGE = 'merge.main'
const COMPOUND_ID = `${PARENT}["+succeeded_group"]`

function succeededChildId(index: number): string {
  return `${PARENT}[k${String(index).padStart(2, '0')}]`
}

function fanOutNodes(): NodeRunSummary[] {
  const nodes: NodeRunSummary[] = [
    node('worker.a', { status: 'SUCCEEDED' }),
    node(PARENT, { kind: 'dynamic_worker', status: 'RUNNING', depends_on: ['worker.a'] }),
    node(MERGE, { kind: 'merge', status: 'RUNNING', depends_on: [PARENT] })
  ]
  for (let i = 1; i <= 11; i++) {
    nodes.push(
      node(succeededChildId(i), {
        kind: 'dynamic_worker',
        status: 'SUCCEEDED',
        depends_on: [],
        parent_dynamic_addr: PARENT
      })
    )
  }
  nodes.push(
    node(`${PARENT}[run]`, {
      kind: 'dynamic_worker',
      status: 'RUNNING',
      depends_on: [],
      parent_dynamic_addr: PARENT
    })
  )
  // No parent_dynamic_addr: the bracket-suffix/base lookup must still link it.
  nodes.push(
    node(`${PARENT}[fail]`, {
      kind: 'dynamic_worker',
      status: 'FAILED',
      depends_on: []
    })
  )
  return nodes
}

function multiColumnNodes(): NodeRunSummary[] {
  return [
    node('worker.a'),
    node('worker.b'),
    node('worker.c', { depends_on: ['worker.a'] }),
    node('worker.d', { depends_on: ['worker.a'] }),
    node('worker.e', { depends_on: ['worker.b'] }),
    node('merge.m', { kind: 'merge', status: 'RUNNING', depends_on: ['worker.c', 'worker.d', 'worker.e'] })
  ]
}

function causalNodes(): NodeRunSummary[] {
  return [
    node('worker.a'),
    node('worker.b', { depends_on: ['worker.a'] }),
    node('worker.c', { depends_on: ['worker.a'] }),
    node('worker.d', { depends_on: ['worker.b'] }),
    node('worker.e', { depends_on: ['worker.c'] }),
    node('worker.f', { depends_on: ['worker.d', 'worker.e'] }),
    node('worker.g'),
    node('worker.h', { depends_on: ['worker.g'] })
  ]
}

interface Rect {
  x: number
  y: number
  w: number
  h: number
}

function overlaps(a: Rect, b: Rect): boolean {
  return a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h
}

describe('dagLayout.ts — exported geometry constants', () => {
  it('pins the card, port, gap and padding constants', () => {
    expect(CARD_COLLAPSED_W).toBe(258)
    expect(CARD_COLLAPSED_H).toBe(88)
    expect(CARD_EXPANDED_W).toBe(456)
    expect(CARD_EXPANDED_H).toBe(336)
    expect(PORT_OFFSET_Y).toBe(44)
    expect(RANK_GAP_X).toBe(96)
    expect(NODE_GAP_Y).toBe(22)
    expect(PADDING_LEFT).toBe(80)
    expect(PADDING_TOP).toBe(76)
    expect(COMPOUND_THRESHOLD).toBe(6)
  })
})

describe('dagLayout.ts — dynamic fan-out fold / unfold', () => {
  it('folds 11 succeeded children into one compound summary node', () => {
    const layout = buildDagLayout(fanOutNodes(), new Set<string>(), false)

    expect(layout.collapsedGroupCount).toBe(11)
    const compound = layout.boxes.get(COMPOUND_ID)
    expect(compound).toBeDefined()
    expect(compound!.isCompoundGroup).toBe(true)
    expect(compound!.status).toBe('SUCCEEDED')
    expect(compound!.kind).toBe('compound_group')
    expect(compound!.label).toContain('11')
    expect(compound!.label).toContain('已完成')
    expect(compound!.deps).toEqual([PARENT])
    expect(compound!.groupedNodes).toHaveLength(11)

    for (let i = 1; i <= 11; i++) {
      expect(layout.boxes.has(succeededChildId(i))).toBe(false)
      expect(layout.edges.some((edge) => edge.key.includes(`${PARENT}[k`))).toBe(false)
    }

    expect(layout.boxes.has(`${PARENT}[run]`)).toBe(true)
    expect(layout.boxes.has(`${PARENT}[fail]`)).toBe(true)
    expect(layout.boxes.get(`${PARENT}[run]`)!.isCompoundGroup).toBe(false)
    expect(layout.boxes.get(`${PARENT}[fail]`)!.status).toBe('FAILED')
  })

  it('re-sinks the raw merge -> parent edge onto every visible child', () => {
    const layout = buildDagLayout(fanOutNodes(), new Set<string>(), false)

    expect(layout.edges.some((edge) => edge.key === `${PARENT}->${MERGE}`)).toBe(false)

    const incoming = layout.edges
      .filter((edge) => edge.targetId === MERGE)
      .map((edge) => edge.sourceId)
      .sort()
    expect(incoming).toEqual([`${PARENT}[fail]`, `${PARENT}[run]`, COMPOUND_ID].sort())

    const merge = layout.boxes.get(MERGE)!
    expect(merge.deps).not.toContain(PARENT)
    expect([...merge.deps].sort()).toEqual(incoming)

    // The compound and each surviving child hang off the dynamic parent.
    expect(layout.edges.some((edge) => edge.key === `${PARENT}->${COMPOUND_ID}`)).toBe(true)
    expect(layout.edges.some((edge) => edge.key === `${PARENT}->${PARENT}[run]`)).toBe(true)
    expect(layout.edges.some((edge) => edge.key === `${PARENT}->${PARENT}[fail]`)).toBe(true)
  })

  it('keeps all 13 children when unfoldSucceededGroups is on', () => {
    const layout = buildDagLayout(fanOutNodes(), new Set<string>(), true)

    expect(layout.collapsedGroupCount).toBe(0)
    expect(layout.boxes.has(COMPOUND_ID)).toBe(false)
    for (let i = 1; i <= 11; i++) {
      expect(layout.boxes.has(succeededChildId(i))).toBe(true)
    }
    expect(layout.boxes.has(`${PARENT}[run]`)).toBe(true)
    expect(layout.boxes.has(`${PARENT}[fail]`)).toBe(true)

    expect(layout.edges.filter((edge) => edge.sourceId === PARENT)).toHaveLength(13)
    expect(layout.edges.filter((edge) => edge.targetId === MERGE)).toHaveLength(13)
    expect(layout.edges.some((edge) => edge.key === `${PARENT}->${MERGE}`)).toBe(false)
  })

  it('auto-links children that omit their parent from depends_on', () => {
    const layout = buildDagLayout(fanOutNodes(), new Set<string>(), true)

    // `[fail]` carries only a bracket-suffix address; `[run]` carries parent_dynamic_addr.
    expect(layout.boxes.get(`${PARENT}[fail]`)!.deps).toEqual([PARENT])
    expect(layout.boxes.get(`${PARENT}[run]`)!.deps).toEqual([PARENT])
    expect(layout.boxes.get(succeededChildId(1))!.deps).toEqual([PARENT])
  })
})

describe('dagLayout.ts — zero overlap under multi-card expansion', () => {
  it('keeps every pair of card rectangles disjoint', () => {
    const expanded = new Set(['worker.a', 'worker.c', 'worker.d'])
    const layout = buildDagLayout(multiColumnNodes(), expanded, false)
    const boxes = [...layout.boxes.values()]

    for (let i = 0; i < boxes.length; i++) {
      for (let j = i + 1; j < boxes.length; j++) {
        expect(
          overlaps(boxes[i], boxes[j]),
          `${boxes[i].id} overlaps ${boxes[j].id}`
        ).toBe(false)
      }
    }

    expect(layout.boxes.get('worker.a')!.w).toBe(CARD_EXPANDED_W)
    expect(layout.boxes.get('worker.a')!.h).toBe(CARD_EXPANDED_H)
    expect(layout.boxes.get('worker.b')!.w).toBe(CARD_COLLAPSED_W)
    expect(layout.boxes.get('worker.b')!.h).toBe(CARD_COLLAPSED_H)
  })

  it('shifts each following column by exactly CARD_EXPANDED_W - CARD_COLLAPSED_W', () => {
    const collapsed = buildDagLayout(multiColumnNodes(), new Set<string>(), false)
    const expanded = buildDagLayout(multiColumnNodes(), new Set(['worker.a', 'worker.c', 'worker.d']), false)

    const shift = CARD_EXPANDED_W - CARD_COLLAPSED_W
    expect(shift).toBe(198)
    expect(collapsed.boxes.get('worker.a')!.x).toBe(PADDING_LEFT)
    expect(expanded.boxes.get('worker.a')!.x).toBe(PADDING_LEFT)

    expect(expanded.boxes.get('worker.c')!.x - collapsed.boxes.get('worker.c')!.x).toBe(shift)
    // rank 2 sits behind both expanded columns.
    expect(expanded.boxes.get('merge.m')!.x - collapsed.boxes.get('merge.m')!.x).toBe(shift * 2)

    const onlyLeft = buildDagLayout(multiColumnNodes(), new Set(['worker.a']), false)
    expect(onlyLeft.boxes.get('worker.c')!.x - collapsed.boxes.get('worker.c')!.x).toBe(shift)
    expect(onlyLeft.boxes.get('merge.m')!.x - collapsed.boxes.get('merge.m')!.x).toBe(shift)
  })

  it('anchors every edge port at y + PORT_OFFSET_Y before and after expansion', () => {
    const collapsed = buildDagLayout(multiColumnNodes(), new Set<string>(), false)
    const expanded = buildDagLayout(multiColumnNodes(), new Set(['worker.a', 'worker.c', 'worker.d']), false)

    for (const layout of [collapsed, expanded]) {
      expect(layout.edges.length).toBeGreaterThan(0)
      for (const edge of layout.edges) {
        const source = layout.boxes.get(edge.sourceId)!
        const target = layout.boxes.get(edge.targetId)!
        expect(edge.sy - source.y).toBe(PORT_OFFSET_Y)
        expect(edge.ty - target.y).toBe(PORT_OFFSET_Y)
        expect(edge.sx).toBe(source.x + source.w)
        expect(edge.tx).toBe(target.x)
      }
    }
  })
})

describe('dagLayout.ts — causal subgraph tracing', () => {
  it('returns every transitive ancestor/descendant and excludes sibling branches', () => {
    const layout = buildDagLayout(causalNodes(), new Set<string>(), false)
    const { connectedNodeIds, connectedEdgeKeys } = computeCausalSubgraph(layout.nodes, 'worker.b')

    expect([...connectedNodeIds].sort()).toEqual(['worker.a', 'worker.b', 'worker.d', 'worker.f'])
    expect([...connectedEdgeKeys].sort()).toEqual(['worker.a->worker.b', 'worker.b->worker.d', 'worker.d->worker.f'])
    expect(connectedNodeIds.has('worker.c')).toBe(false)
    expect(connectedNodeIds.has('worker.e')).toBe(false)
    expect(connectedNodeIds.has('worker.g')).toBe(false)
  })

  it('returns empty sets for an absent focus', () => {
    const layout = buildDagLayout(causalNodes(), new Set<string>(), false)

    const noFocus = computeCausalSubgraph(layout.nodes)
    expect(noFocus.connectedNodeIds.size).toBe(0)
    expect(noFocus.connectedEdgeKeys.size).toBe(0)

    const unknown = computeCausalSubgraph(layout.nodes, 'worker.zzz')
    expect(unknown.connectedNodeIds.size).toBe(0)
    expect(unknown.connectedEdgeKeys.size).toBe(0)
  })

  it('builds one-pass adjacency maps instead of rescanning nodes per step', () => {
    const source = dagLayoutSource
    const start = source.indexOf('export function computeCausalSubgraph')
    expect(start).toBeGreaterThanOrEqual(0)
    const body = source.slice(start)

    expect(body).toContain('dependentsById')
    expect(body).toContain('depsById')
    // An O(V × E) implementation would scan `deps` with `.includes(` inside the walk.
    expect(body).not.toContain('.includes(')
  })
})

describe('dagLayout.ts — rank, guides, world bounds, cycles', () => {
  it('assigns longest-path ranks', () => {
    const layout = buildDagLayout(
      [
        node('worker.a'),
        node('worker.b', { depends_on: ['worker.a'] }),
        node('worker.c', { depends_on: ['worker.b'] })
      ],
      new Set<string>(),
      false
    )

    expect(layout.boxes.get('worker.a')!.rank).toBe(0)
    expect(layout.boxes.get('worker.b')!.rank).toBe(1)
    expect(layout.boxes.get('worker.c')!.rank).toBe(2)
  })

  it('emits monotonic rank guides whose x matches the node columns', () => {
    const layout = buildDagLayout(multiColumnNodes(), new Set<string>(), false)

    expect(layout.rankGuides.map((guide) => guide.rank)).toEqual([0, 1, 2])
    expect(layout.rankGuides[0].x).toBe(PADDING_LEFT)
    for (let i = 1; i < layout.rankGuides.length; i++) {
      const prev = layout.rankGuides[i - 1]
      const current = layout.rankGuides[i]
      expect(current.x).toBeGreaterThan(prev.x)
      expect(current.x).toBe(prev.x + prev.w + RANK_GAP_X)
    }
    for (const guide of layout.rankGuides) {
      for (const box of layout.boxes.values()) {
        if (box.rank === guide.rank) {
          expect(box.x).toBe(guide.x)
          expect(box.w).toBe(guide.w)
        }
      }
    }
  })

  it('bounds every box strictly inside the world plus padding', () => {
    const layout = buildDagLayout(multiColumnNodes(), new Set(['worker.a', 'worker.c']), false)

    expect(layout.worldWidth).toBeGreaterThan(0)
    expect(layout.worldHeight).toBeGreaterThan(0)
    let maxRight = 0
    let maxBottom = 0
    for (const box of layout.boxes.values()) {
      expect(box.x).toBeGreaterThanOrEqual(0)
      expect(box.y).toBeGreaterThanOrEqual(0)
      expect(box.x + box.w).toBeLessThan(layout.worldWidth)
      expect(box.y + box.h).toBeLessThan(layout.worldHeight)
      maxRight = Math.max(maxRight, box.x + box.w)
      maxBottom = Math.max(maxBottom, box.y + box.h)
    }
    expect(layout.worldWidth).toBe(maxRight + PADDING_LEFT)
    expect(layout.worldHeight).toBe(maxBottom + PADDING_TOP)
  })

  it('terminates on a dependency cycle', () => {
    const layout = buildDagLayout(
      [
        node('worker.a', { depends_on: ['worker.b'] }),
        node('worker.b', { depends_on: ['worker.a'] })
      ],
      new Set<string>(),
      false
    )

    expect(layout.nodes).toHaveLength(2)
    expect(layout.edges.map((edge) => edge.key).sort()).toEqual([
      'worker.a->worker.b',
      'worker.b->worker.a'
    ])
    for (const box of layout.nodes) {
      expect(Number.isFinite(box.rank)).toBe(true)
    }
  })

  it('produces identical geometry for shuffled input', () => {
    const nodes = fanOutNodes()
    const forward = buildDagLayout(nodes, new Set<string>(), false)
    const reversed = buildDagLayout([...nodes].reverse(), new Set<string>(), false)

    expect(reversed.nodes.map((n) => n.id)).toEqual(forward.nodes.map((n) => n.id))
    for (const box of forward.nodes) {
      const other = reversed.boxes.get(box.id)!
      expect({ x: other.x, y: other.y, w: other.w, h: other.h, rank: other.rank }).toEqual({
        x: box.x,
        y: box.y,
        w: box.w,
        h: box.h,
        rank: box.rank
      })
    }
    expect(buildDagGeometryKey([...nodes].reverse(), new Set<string>(), false)).toBe(
      buildDagGeometryKey(nodes, new Set<string>(), false)
    )
  })
})

describe('dagLayout.ts — structural geometry key', () => {
  function keyNodes(): NodeRunSummary[] {
    return [
      node('worker.a', { current_epoch: 1, work_branch: 'branch-a', commit_sha: 'sha-a' }),
      node('worker.b', { depends_on: ['worker.a'], status: 'RUNNING' }),
      node('dynamic_worker.p', { kind: 'dynamic_worker', depends_on: ['worker.b'], status: 'RUNNING' }),
      node('dynamic_worker.p[k1]', {
        kind: 'dynamic_worker',
        status: 'RUNNING',
        depends_on: [],
        parent_dynamic_addr: 'dynamic_worker.p'
      }),
      node('merge.m', { kind: 'merge', depends_on: ['dynamic_worker.p'], status: 'RUNNING' })
    ]
  }

  it('stays stable under pure visual churn', () => {
    const baseline = buildDagGeometryKey(keyNodes(), new Set<string>(), false)

    const churned = keyNodes()
    churned[0] = node('worker.a', {
      current_epoch: 99,
      work_branch: 'branch-z',
      commit_sha: 'sha-z',
      error_message: 'transient failure'
    })
    const child = churned.find((n) => n.canonical_address === 'dynamic_worker.p[k1]')!
    for (const status of ['QUEUED_SLOT', 'RUNNING', 'WAITING_HUMAN', 'FAILED'] as const) {
      child.status = status
      expect(buildDagGeometryKey(churned, new Set<string>(), false)).toBe(baseline)
    }
  })

  it('changes when structural topology changes', () => {
    const baseline = buildDagGeometryKey(keyNodes(), new Set<string>(), false)

    const depsChanged = keyNodes()
    depsChanged[1] = node('worker.b', { depends_on: [], status: 'RUNNING' })
    expect(buildDagGeometryKey(depsChanged, new Set<string>(), false)).not.toBe(baseline)

    const parentChanged = keyNodes()
    parentChanged[3] = node('dynamic_worker.p[k1]', {
      kind: 'dynamic_worker',
      status: 'RUNNING',
      depends_on: [],
      parent_dynamic_addr: 'dynamic_worker.other'
    })
    expect(buildDagGeometryKey(parentChanged, new Set<string>(), false)).not.toBe(baseline)

    expect(buildDagGeometryKey(keyNodes(), new Set(['worker.b']), false)).not.toBe(baseline)
    expect(buildDagGeometryKey(keyNodes(), new Set<string>(), true)).not.toBe(baseline)

    const folded = keyNodes()
    const foldedChild = folded.find((n) => n.canonical_address === 'dynamic_worker.p[k1]')!
    foldedChild.status = 'SUCCEEDED'
    expect(buildDagGeometryKey(folded, new Set<string>(), false)).not.toBe(baseline)
  })
})

describe('dagLayout.ts — fold threshold boundary and expanded-child exclusion', () => {
  const boundaryParent = 'dynamic_worker.bound'
  const boundaryCompound = `${boundaryParent}["+succeeded_group"]`

  function boundaryNodes(childCount: number): NodeRunSummary[] {
    const nodes: NodeRunSummary[] = [
      node('worker.root'),
      node(boundaryParent, {
        kind: 'dynamic_worker',
        status: 'RUNNING',
        depends_on: ['worker.root']
      })
    ]
    for (let i = 1; i <= childCount; i++) {
      nodes.push(
        node(`${boundaryParent}[b${String(i).padStart(2, '0')}]`, {
          kind: 'dynamic_worker',
          status: 'SUCCEEDED',
          depends_on: [],
          parent_dynamic_addr: boundaryParent
        })
      )
    }
    return nodes
  }

  it('does not fold exactly COMPOUND_THRESHOLD (6) eligible children', () => {
    expect(COMPOUND_THRESHOLD).toBe(6)
    const layout = buildDagLayout(boundaryNodes(6), new Set<string>(), false)

    expect(layout.collapsedGroupCount).toBe(0)
    expect(layout.boxes.has(boundaryCompound)).toBe(false)
    for (let i = 1; i <= 6; i++) {
      expect(
        layout.boxes.has(`${boundaryParent}[b${String(i).padStart(2, '0')}]`)
      ).toBe(true)
    }
  })

  it('folds exactly 7 eligible children into one compound node', () => {
    const layout = buildDagLayout(boundaryNodes(7), new Set<string>(), false)

    expect(layout.collapsedGroupCount).toBe(7)
    const compound = layout.boxes.get(boundaryCompound)
    expect(compound).toBeDefined()
    expect(compound!.label).toContain('7')
    expect(compound!.label).toContain('已完成')
    for (let i = 1; i <= 7; i++) {
      expect(
        layout.boxes.has(`${boundaryParent}[b${String(i).padStart(2, '0')}]`)
      ).toBe(false)
    }
  })

  it('keeps an expanded SUCCEEDED child as a real card and excludes it from the fold', () => {
    const expandedChild = `${PARENT}[k01]`
    const layout = buildDagLayout(fanOutNodes(), new Set([expandedChild]), false)

    // The other 10 eligible children fold; the expanded one stays real.
    expect(layout.collapsedGroupCount).toBe(10)
    const compound = layout.boxes.get(COMPOUND_ID)!
    expect(compound).toBeDefined()
    expect(compound.label).toContain('10')
    expect(compound.groupedNodes).toHaveLength(10)
    expect(compound.groupedNodes!.some((n) => (n.canonical_address || n.address) === expandedChild)).toBe(
      false
    )

    const kept = layout.boxes.get(expandedChild)
    expect(kept).toBeDefined()
    expect(kept!.isCompoundGroup).toBe(false)
    expect(kept!.w).toBe(CARD_EXPANDED_W)
    expect(kept!.h).toBe(CARD_EXPANDED_H)
    expect(layout.edges.some((edge) => edge.key === `${PARENT}->${expandedChild}`)).toBe(true)
  })
})

describe('dagLayout.ts — barycenter ordering uses only the preceding column', () => {
  it('ignores skip-rank predecessors when ordering a column', () => {
    const nodes: NodeRunSummary[] = [
      node('a'),
      node('b'),
      node('c'),
      node('u', { depends_on: ['a'] }),
      node('v', { depends_on: ['c'] }),
      node('x', { depends_on: ['v', 'a'] }),
      node('y', { depends_on: ['u', 'c'] })
    ]
    const layout = buildDagLayout(nodes, new Set<string>(), false)

    expect(layout.boxes.get('u')!.rank).toBe(1)
    expect(layout.boxes.get('v')!.rank).toBe(1)
    expect(layout.boxes.get('x')!.rank).toBe(2)
    expect(layout.boxes.get('y')!.rank).toBe(2)

    const columnTwo = ['x', 'y']
      .map((id) => layout.boxes.get(id)!)
      .sort((left, right) => left.y - right.y)
      .map((entry) => entry.id)

    // Barycenter over rank-1 predecessors only: y <- u (0.0) sorts before x <- v (1.0).
    expect(columnTwo).toEqual(['y', 'x'])
  })
})

describe('dagLayout.ts — causal tracing through cycles with an outgoing tail', () => {
  it('still reaches descendants whose only path runs through a visited ancestor', () => {
    const nodes: NodeRunSummary[] = [
      node('cycle.focus', { depends_on: ['cycle.ancestor'] }),
      node('cycle.ancestor', { depends_on: ['cycle.focus'] }),
      node('cycle.tail', { depends_on: ['cycle.ancestor'] })
    ]
    const layout = buildDagLayout(nodes, new Set<string>(), false)

    expect(layout.edges.some((edge) => edge.key === 'cycle.ancestor->cycle.tail')).toBe(true)

    const { connectedNodeIds, connectedEdgeKeys } = computeCausalSubgraph(layout.nodes, 'cycle.focus')

    expect([...connectedNodeIds].sort()).toEqual(['cycle.ancestor', 'cycle.focus', 'cycle.tail'])
    expect([...connectedEdgeKeys].sort()).toEqual([
      'cycle.ancestor->cycle.focus',
      'cycle.ancestor->cycle.tail',
      'cycle.focus->cycle.ancestor'
    ])
  })
})
