import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { h, nextTick } from 'vue'
import type { NodeRunSummary } from '../api/types'

// Spy on the geometry module without losing its real implementation: story 5 asserts that a pure
// status/epoch refresh never re-runs `buildDagLayout`.
vi.mock('../lib/dagLayout', { spy: true })

import DagCanvas from './DagCanvas.vue'
import { buildDagLayout, buildDagGeometryKey } from '../lib/dagLayout'

const PARENT = 'dynamic_worker.fanout'
const MERGE = 'merge.main'
const COMPOUND_ID = `${PARENT}["+succeeded_group"]`

interface CanvasVm {
  panX: number
  panY: number
  zoom: number
  cameraCommitCount: number
  focusNode(nodeAddr: string, animate?: boolean): void
  fitGraph(animate?: boolean): void
}

interface CanvasProps {
  nodes: NodeRunSummary[]
  focusedNodeAddr?: string
  expandedNodeAddrs?: ReadonlySet<string>
  unfoldSucceededGroups?: boolean
  pathSpotlight?: boolean
  searchQuery?: string
  expandedRevisions?: Record<string, number>
}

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

function fanOutFixture(): NodeRunSummary[] {
  const nodes: NodeRunSummary[] = [
    node('worker.source', { status: 'SUCCEEDED' }),
    node(PARENT, { kind: 'dynamic_worker', status: 'RUNNING', depends_on: ['worker.source'] }),
    node(`${PARENT}[live]`, {
      kind: 'dynamic_worker',
      status: 'RUNNING',
      parent_dynamic_addr: PARENT
    }),
    node(`${PARENT}[bad]`, {
      kind: 'dynamic_worker',
      status: 'FAILED',
      parent_dynamic_addr: PARENT
    }),
    node(MERGE, { kind: 'merge', status: 'PENDING', current_epoch: 0, depends_on: [PARENT] })
  ]
  for (let i = 1; i <= 8; i++) {
    nodes.push(
      node(`${PARENT}[ok${i}]`, {
        kind: 'dynamic_worker',
        status: 'SUCCEEDED',
        parent_dynamic_addr: PARENT
      })
    )
  }
  return nodes
}

function spotlightFixture(): NodeRunSummary[] {
  return [
    node('worker.root'),
    node('worker.mid', { depends_on: ['worker.root'] }),
    node('worker.tip', { depends_on: ['worker.mid'] }),
    node('merge.main', { kind: 'merge', status: 'PENDING', depends_on: ['worker.mid'] }),
    node('worker.other'),
    node('worker.idle', { status: 'PENDING' }),
    node('worker.live', { status: 'RUNNING' }),
    node('worker.gate', { status: 'WAITING_HUMAN' }),
    node('worker.bad', { status: 'FAILED' })
  ]
}

function mountCanvas(props: CanvasProps, slots: Record<string, string> = {}): VueWrapper {
  return mount(DagCanvas, {
    props: props as never,
    slots
  })
}

function vmOf(wrapper: VueWrapper): CanvasVm {
  return wrapper.vm as unknown as CanvasVm
}

function cardByAddr(wrapper: VueWrapper, addr: string) {
  return wrapper
    .findAll('[data-testid="dag-node-card"]')
    .find((card) => card.attributes('data-node-addr') === addr)
}

function card(wrapper: VueWrapper, addr: string) {
  const found = cardByAddr(wrapper, addr)
  expect(found, `expected a card for ${addr}`).toBeDefined()
  return found!
}

/**
 * JSDOM has no `PointerEvent` constructor; a `MouseEvent` carrying a `pointerId` is enough for the
 * component, which only reads `pointerId`, `clientX` and `clientY`.
 */
function pointer(
  target: EventTarget,
  type: string,
  init: { pointerId: number; clientX?: number; clientY?: number }
) {
  const ev = new MouseEvent(type, {
    bubbles: true,
    cancelable: true,
    clientX: init.clientX ?? 0,
    clientY: init.clientY ?? 0
  })
  Object.defineProperty(ev, 'pointerId', { value: init.pointerId })
  target.dispatchEvent(ev)
  return ev
}

function wheel(
  target: Element,
  init: { deltaY: number; x?: number; y?: number; ctrlKey?: boolean; metaKey?: boolean }
): WheelEvent {
  const ev = new WheelEvent('wheel', {
    bubbles: true,
    cancelable: true,
    deltaY: init.deltaY,
    clientX: init.x ?? 0,
    clientY: init.y ?? 0,
    ctrlKey: init.ctrlKey ?? false,
    metaKey: init.metaKey ?? false
  })
  target.dispatchEvent(ev)
  return ev
}

function sleep(ms: number): Promise<void> {
  return new Promise<void>((resolve) => setTimeout(resolve, ms))
}

function nextFrame(): Promise<void> {
  if (typeof window.requestAnimationFrame !== 'function') {
    return Promise.resolve()
  }
  return new Promise<void>((resolve) => window.requestAnimationFrame(() => resolve()))
}

/** Let the single rAF commit job run and the Vue DOM flush observe it. */
async function settle(): Promise<void> {
  await nextFrame()
  await nextTick()
  await nextFrame()
  await nextTick()
}

describe('DagCanvas.vue — layered edges, cards and compound groups (story 1)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('splits static and running-flow edges, renders compound groups and the card DOM contract', async () => {
    const nodes = fanOutFixture()
    const wrapper = mountCanvas({ nodes })

    const staticPaths = wrapper.findAll('.dag-edges-static path')
    const activePaths = wrapper.findAll('.dag-edges-active path')
    expect(staticPaths.length).toBeGreaterThanOrEqual(1)
    expect(activePaths.length).toBeGreaterThanOrEqual(1)
    expect(activePaths.some((p) => p.classes().includes('edge-running-flow'))).toBe(true)
    expect(staticPaths.some((p) => p.classes().includes('edge-running-flow'))).toBe(false)

    const staticSvg = wrapper.find('svg.dag-edges-static')
    const activeSvg = wrapper.find('svg.dag-edges-active')
    expect(staticSvg.exists()).toBe(true)
    expect(activeSvg.exists()).toBe(true)
    expect(Number(staticSvg.attributes('width'))).toBeGreaterThan(0)
    expect(Number(staticSvg.attributes('height'))).toBeGreaterThan(0)
    expect(activeSvg.attributes('width')).toBe(staticSvg.attributes('width'))

    const compound = card(wrapper, COMPOUND_ID)
    expect(compound.text()).toContain('+ 8 个已完成并行切片')

    const unfoldButton = compound.find('[data-testid="dag-compound-expand"]')
    expect(unfoldButton.exists()).toBe(true)
    await unfoldButton.trigger('click')
    expect(wrapper.emitted('toggle-unfold-groups')).toHaveLength(1)

    // Folded children are represented by the compound card only (the layout engine owns folding).
    const foldedAddrs = nodes
      .filter((n) => n.parent_dynamic_addr === PARENT && n.status === 'SUCCEEDED')
      .map((n) => n.canonical_address || n.address)
    expect(foldedAddrs).toHaveLength(8)
    for (const addr of foldedAddrs) {
      expect(cardByAddr(wrapper, addr), `folded child ${addr} must not render`).toBeUndefined()
    }

    for (const expected of nodes) {
      const addr = expected.canonical_address || expected.address
      if (foldedAddrs.includes(addr)) continue
      const el = card(wrapper, addr)
      expect(el.attributes('data-testid')).toBe('dag-node-card')
      expect(el.text()).toContain(expected.kind)
      expect(el.text()).toContain(expected.status)
      expect(el.text()).toContain(`e${expected.current_epoch}`)
    }
    // `e0` must be rendered literally too (merge.main has current_epoch 0).
    expect(card(wrapper, MERGE).text()).toContain('e0')

    // `unfoldSucceededGroups` restores every folded child as a first-class card.
    const unfolded = mountCanvas({ nodes: fanOutFixture(), unfoldSucceededGroups: true })
    expect(cardByAddr(unfolded, COMPOUND_ID)).toBeUndefined()
    for (const addr of foldedAddrs) {
      expect(card(unfolded, addr).text()).toContain('SUCCEEDED')
    }
    expect(unfolded.findAll('[data-testid="dag-node-card"]')).toHaveLength(nodes.length)
  })

  it('renders the expanded slot body only for expanded non-compound nodes and stops pan on it', async () => {
    const wrapper = mountCanvas(
      { nodes: fanOutFixture(), expandedNodeAddrs: new Set(['worker.source']) },
      { expanded: '<div class="custom-scroll"><div class="inner">logs</div></div>' }
    )

    expect(wrapper.find('.dag-card-expanded-body').exists()).toBe(true)
    expect(wrapper.findAll('.dag-card-expanded-body')).toHaveLength(1)
    expect(card(wrapper, 'worker.source').classes()).toContain('is-expanded')
    expect(wrapper.find('.dag-card-expanded-body').attributes('data-stop-pan')).toBe('1')
    expect(wrapper.find('.dag-card-expanded-body').find('.custom-scroll').exists()).toBe(true)
    expect(card(wrapper, COMPOUND_ID).find('.dag-card-expanded-body').exists()).toBe(false)
  })
})

describe('DagCanvas.vue — cursor-anchored wheel zoom, scroller non-hijack, LOD (story 2)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('zooms towards the cursor, mounts .lod-far under 46 % and clamps at 0.18 / 1.85', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const viewport = wrapper.find('.dag-viewport')

    expect(vm.zoom).toBe(1)
    const worldXBefore = (480 - vm.panX) / vm.zoom

    for (let i = 0; i < 6; i++) {
      wheel(viewport.element, { deltaY: 120, x: 480, y: 300 })
    }
    await settle()

    expect(vm.zoom).toBeLessThan(0.46)
    expect(vm.zoom).toBeGreaterThan(0.18)
    expect((480 - vm.panX) / vm.zoom).toBeCloseTo(worldXBefore, 6)

    const world = wrapper.find('.dag-world')
    expect(world.classes()).toContain('lod-far')
    expect((world.element as HTMLElement).style.transform).toBe(
      `translate(${vm.panX}px, ${vm.panY}px) scale(${vm.zoom})`
    )
    expect(wrapper.find('[data-testid="dag-zoom-value"]').text()).toBe(
      `${Math.round(vm.zoom * 100)}%`
    )

    for (let i = 0; i < 6; i++) {
      wheel(viewport.element, { deltaY: 120, x: 480, y: 300 })
    }
    await settle()
    expect(vm.zoom).toBe(0.18)

    for (let i = 0; i < 40; i++) {
      wheel(viewport.element, { deltaY: -120, x: 480, y: 300 })
    }
    await settle()
    expect(vm.zoom).toBe(1.85)
    expect(wrapper.find('.dag-world').classes()).not.toContain('lod-far')
  })

  it('coalesces a burst into one commit per frame with the same composed scale', async () => {
    const burst = mountCanvas({ nodes: fanOutFixture() })
    const burstViewport = burst.find('.dag-viewport')
    for (let i = 0; i < 6; i++) {
      wheel(burstViewport.element, { deltaY: 120, x: 480, y: 300 })
    }
    await settle()

    const sequential = mountCanvas({ nodes: fanOutFixture() })
    const sequentialViewport = sequential.find('.dag-viewport')
    for (let i = 0; i < 6; i++) {
      wheel(sequentialViewport.element, { deltaY: 120, x: 480, y: 300 })
      await settle()
    }

    expect(vmOf(burst).zoom).toBeCloseTo(vmOf(sequential).zoom, 9)
    expect(vmOf(burst).zoom).toBeLessThan(0.46)
  })

  it('leaves .custom-scroll wheel scrolling alone unless Ctrl/Meta is held', async () => {
    const wrapper = mountCanvas(
      { nodes: fanOutFixture(), expandedNodeAddrs: new Set(['worker.source']) },
      { expanded: '<div class="custom-scroll"><div class="inner">logs</div></div>' }
    )
    const vm = vmOf(wrapper)
    const inner = wrapper.find('.custom-scroll .inner')
    expect(inner.exists()).toBe(true)

    const plain = wheel(inner.element, { deltaY: 240, x: 200, y: 200 })
    await settle()
    expect(vm.zoom).toBe(1)
    expect(plain.defaultPrevented).toBe(false)

    const forced = wheel(inner.element, { deltaY: 240, x: 200, y: 200, ctrlKey: true })
    await settle()
    expect(forced.defaultPrevented).toBe(true)
    expect(vm.zoom).toBeLessThan(1)
  })
})

describe('DagCanvas.vue — causal spotlight never dims live nodes (story 3)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('dims unrelated completed/pending cards but keeps every live card hot', () => {
    const wrapper = mountCanvas({
      nodes: spotlightFixture(),
      focusedNodeAddr: 'worker.mid',
      pathSpotlight: true
    })

    for (const addr of ['worker.other', 'worker.idle']) {
      expect(card(wrapper, addr).classes()).toContain('is-dimmed-spotlight')
    }

    for (const addr of ['worker.live', 'worker.gate', 'worker.bad']) {
      const classes = card(wrapper, addr).classes()
      expect(classes).not.toContain('is-dimmed-spotlight')
      expect(classes).toContain('is-hot-live')
    }

    for (const addr of ['worker.root', 'worker.mid', 'worker.tip', 'merge.main']) {
      const classes = card(wrapper, addr).classes()
      expect(classes).not.toContain('is-dimmed-spotlight')
      expect(classes).not.toContain('is-dimmed-search')
    }
    expect(card(wrapper, 'worker.mid').classes()).toContain('is-focused')
  })

  it('gives a non-matching search dimming precedence over spotlight dimming', () => {
    const wrapper = mountCanvas({
      nodes: spotlightFixture(),
      focusedNodeAddr: 'worker.mid',
      searchQuery: 'merge'
    })

    expect(card(wrapper, 'merge.main').classes()).not.toContain('is-dimmed-search')
    for (const addr of ['worker.root', 'worker.other', 'worker.live', 'worker.bad']) {
      expect(card(wrapper, addr).classes()).toContain('is-dimmed-search')
      expect(card(wrapper, addr).classes()).not.toContain('is-dimmed-spotlight')
    }
  })

  it('keeps a WAITING_HUMAN node hot in search state while RUNNING/FAILED stay dimmed', () => {
    const wrapper = mountCanvas({
      nodes: spotlightFixture(),
      focusedNodeAddr: 'worker.mid',
      searchQuery: 'merge'
    })

    const gate = card(wrapper, 'worker.gate').classes()
    expect(gate).toContain('is-hot-live')
    expect(gate).not.toContain('is-dimmed-search')

    for (const addr of ['worker.live', 'worker.bad']) {
      const classes = card(wrapper, addr).classes()
      expect(classes).toContain('is-dimmed-search')
      expect(classes).not.toContain('is-hot-live')
    }
  })
})

describe('DagCanvas.vue — minimap navigation, collapse, drag and focusNode (story 4)', () => {
  const originalInnerWidth = window.innerWidth

  beforeEach(() => {
    vi.clearAllMocks()
  })

  afterEach(() => {
    Object.defineProperty(window, 'innerWidth', {
      configurable: true,
      writable: true,
      value: originalInnerWidth
    })
  })

  it('centres the requested box at the 960x600 fallback viewport centre', async () => {
    const nodes = fanOutFixture()
    const layout = buildDagLayout(nodes)
    const wrapper = mountCanvas({ nodes })
    const vm = vmOf(wrapper)

    vm.focusNode(MERGE, false)
    await nextTick()

    const box = layout.boxes.get(MERGE)!
    expect(vm.zoom).toBeGreaterThanOrEqual(0.78)
    expect(vm.panX + (box.x + box.w / 2) * vm.zoom).toBeCloseTo(480, 6)
    expect(vm.panY + (box.y + box.h / 2) * vm.zoom).toBeCloseTo(300, 6)

    vm.focusNode('does.not.exist', false)
    await nextTick()
    expect(vm.zoom).toBeGreaterThanOrEqual(0.78)
  })

  it('fits the whole world inside the clamped zoom range', async () => {
    const nodes = fanOutFixture()
    const layout = buildDagLayout(nodes)
    const wrapper = mountCanvas({ nodes })
    const vm = vmOf(wrapper)

    vm.fitGraph(false)
    await nextTick()

    expect(vm.zoom).toBeGreaterThanOrEqual(0.18)
    expect(vm.zoom).toBeLessThanOrEqual(1.85)
    expect(vm.panX + (layout.worldWidth / 2) * vm.zoom).toBeCloseTo(480, 6)
    expect(vm.panY + (layout.worldHeight / 2) * vm.zoom).toBeCloseTo(300, 6)
  })

  it('draws only node rects plus one viewport rect in the thumbnail', () => {
    const nodes = fanOutFixture()
    const layout = buildDagLayout(nodes)
    const wrapper = mountCanvas({ nodes })

    const minimap = wrapper.find('[data-testid="dag-minimap"]')
    expect(minimap.exists()).toBe(true)
    expect(minimap.attributes('viewBox')).toBe(`0 0 ${layout.worldWidth} ${layout.worldHeight}`)
    expect(minimap.findAll('line')).toHaveLength(0)
    expect(minimap.findAll('path')).toHaveLength(0)
    expect(minimap.findAll('rect')).toHaveLength(layout.nodes.length + 1)
    expect(minimap.findAll('.dag-minimap-viewport-rect')).toHaveLength(1)
  })

  it('teleports the camera from a minimap pointerdown without changing zoom', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const minimap = wrapper.find('[data-testid="dag-minimap"]')

    const before = { panX: vm.panX, panY: vm.panY, zoom: vm.zoom }
    pointer(minimap.element, 'pointerdown', { pointerId: 11, clientX: 40, clientY: 30 })
    await settle()

    expect(vm.zoom).toBe(before.zoom)
    expect(vm.panX).not.toBe(before.panX)
    expect(vm.panY).not.toBe(before.panY)
    expect(Number.isFinite(vm.panX)).toBe(true)
    expect(Number.isFinite(vm.panY)).toBe(true)
    pointer(window, 'pointerup', { pointerId: 11 })
  })

  it('clamps the dragged panel inside the viewport and never moves the camera', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const panel = wrapper.find('.dag-minimap-panel')
    const handle = wrapper.find('[data-testid="dag-minimap-drag-handle"]')
    expect(handle.exists()).toBe(true)

    const camera = { panX: vm.panX, panY: vm.panY, zoom: vm.zoom }
    pointer(handle.element, 'pointerdown', { pointerId: 3, clientX: 900, clientY: 560 })
    pointer(window, 'pointermove', { pointerId: 3, clientX: 5900, clientY: 5560 })
    await settle()

    expect((panel.element as HTMLElement).style.left).toBe('724px')
    expect((panel.element as HTMLElement).style.top).toBe('448px')
    expect(vm.panX).toBe(camera.panX)
    expect(vm.panY).toBe(camera.panY)
    expect(vm.zoom).toBe(camera.zoom)

    pointer(window, 'pointermove', { pointerId: 3, clientX: -5000, clientY: -5000 })
    await settle()
    expect((panel.element as HTMLElement).style.left).toBe('8px')
    expect((panel.element as HTMLElement).style.top).toBe('8px')
    pointer(window, 'pointerup', { pointerId: 3 })
  })

  it('unmounts the thumbnail when collapsed and restores it on the second toggle', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const toggle = wrapper.find('[data-testid="dag-minimap-toggle"]')

    expect(wrapper.find('[data-testid="dag-minimap"]').exists()).toBe(true)
    await toggle.trigger('click')
    expect(wrapper.find('[data-testid="dag-minimap"]').exists()).toBe(false)
    await toggle.trigger('click')
    expect(wrapper.find('[data-testid="dag-minimap"]').exists()).toBe(true)
  })

  it('starts collapsed on a narrow viewport', () => {
    Object.defineProperty(window, 'innerWidth', {
      configurable: true,
      writable: true,
      value: 520
    })
    const wrapper = mountCanvas({ nodes: fanOutFixture() })

    expect(wrapper.find('[data-testid="dag-minimap"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="dag-minimap-toggle"]').exists()).toBe(true)
  })
})

describe('DagCanvas.vue — geometry caching and pinch zoom (story 5)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('projects status/epoch churn without re-running the layout engine', async () => {
    const nodes = [
      node('worker.a', { status: 'QUEUED_SLOT', current_epoch: 1 }),
      node(MERGE, { kind: 'merge', status: 'PENDING', depends_on: ['worker.a'] })
    ]
    const wrapper = mountCanvas({ nodes })

    expect(vi.mocked(buildDagLayout).mock.calls.length).toBe(1)
    expect(vi.mocked(buildDagGeometryKey).mock.calls.length).toBe(1)
    expect(card(wrapper, 'worker.a').text()).toContain('QUEUED_SLOT')
    expect(card(wrapper, 'worker.a').text()).toContain('e1')

    await wrapper.setProps({
      nodes: [
        node('worker.a', { status: 'RUNNING', current_epoch: 2 }),
        node(MERGE, { kind: 'merge', status: 'PENDING', depends_on: ['worker.a'] })
      ]
    })
    await nextTick()

    expect(card(wrapper, 'worker.a').text()).toContain('RUNNING')
    expect(card(wrapper, 'worker.a').text()).toContain('e2')
    expect(vi.mocked(buildDagLayout).mock.calls.length).toBe(1)
    expect(vi.mocked(buildDagGeometryKey).mock.calls.length).toBeGreaterThanOrEqual(2)
  })

  it('pinches around the finger midpoint and resets cleanly after pointercancel', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const viewport = wrapper.find('.dag-viewport')

    pointer(viewport.element, 'pointerdown', { pointerId: 1, clientX: 100, clientY: 100 })
    pointer(viewport.element, 'pointerdown', { pointerId: 2, clientX: 200, clientY: 100 })
    pointer(window, 'pointermove', { pointerId: 2, clientX: 300, clientY: 100 })
    await settle()

    // Distance doubled (100 -> 200) so the raw ratio is 2 and clamps at 1.85.
    expect(vm.zoom).toBeCloseTo(1.85, 6)

    pointer(window, 'pointercancel', { pointerId: 1 })
    pointer(window, 'pointercancel', { pointerId: 2 })
    await settle()

    const panBefore = vm.panX
    const zoomBefore = vm.zoom
    pointer(viewport.element, 'pointerdown', { pointerId: 3, clientX: 400, clientY: 400 })
    pointer(window, 'pointermove', { pointerId: 3, clientX: 460, clientY: 430 })
    await settle()

    expect(vm.zoom).toBe(zoomBefore)
    expect(vm.panX).not.toBe(panBefore)
    pointer(window, 'pointerup', { pointerId: 3 })
  })

  it('ignores pointer events that start on interactive chrome', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const panBefore = vm.panX
    const handle = wrapper.find('[data-testid="dag-minimap-drag-handle"]')

    pointer(handle.element, 'pointerdown', { pointerId: 21, clientX: 10, clientY: 10 })
    pointer(window, 'pointermove', { pointerId: 21, clientX: 210, clientY: 210 })
    await settle()

    expect(vm.panX).toBe(panBefore)
    pointer(window, 'pointerup', { pointerId: 21 })
  })
})

/**
 * QC-001 — a geometry rebuild must repaint every surviving card box and edge path, and the
 * `expanded` slot must follow the live summary instead of a cached vnode.
 */
describe('DagCanvas.vue — render caches invalidate on geometry rebuild (QC-001)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('repaints surviving card positions and edge paths after a layout rebuild', async () => {
    const nodes = spotlightFixture()
    const before = buildDagLayout(nodes)
    const wrapper = mountCanvas({ nodes })

    const boxBefore = before.boxes.get('worker.tip')!
    expect((card(wrapper, 'worker.tip').element as HTMLElement).style.left).toBe(
      `${boxBefore.x}px`
    )

    await wrapper.setProps({ nodes, expandedNodeAddrs: new Set(['worker.mid']) })
    await nextTick()

    const after = buildDagLayout(nodes, new Set(['worker.mid']))
    const boxAfter = after.boxes.get('worker.tip')!
    // The fixture must actually move the surviving card, otherwise the regression is vacuous.
    expect(boxAfter.x === boxBefore.x && boxAfter.y === boxBefore.y).toBe(false)

    const survivor = card(wrapper, 'worker.tip').element as HTMLElement
    expect(survivor.style.left).toBe(`${boxAfter.x}px`)
    expect(survivor.style.top).toBe(`${boxAfter.y}px`)

    const domPaths = wrapper
      .findAll('.dag-edges-static path')
      .map((p) => p.attributes('d') ?? '')
      .sort()
    expect(domPaths).toEqual(after.edges.map((edge) => edge.path).sort())
  })

  it('refreshes the expanded slot when the live summary changes at constant geometry', async () => {
    const makeNodes = (sha: string): NodeRunSummary[] => [
      node('worker.a', { status: 'RUNNING', current_epoch: 1, commit_sha: sha }),
      node(MERGE, { kind: 'merge', status: 'PENDING', depends_on: ['worker.a'] })
    ]
    const wrapper = mountCanvas(
      { nodes: makeNodes('sha-one'), expandedNodeAddrs: new Set(['worker.a']) },
      { expanded: '<div class="slot-sha">{{ params.node.commit_sha }}</div>' }
    )

    expect(wrapper.find('.slot-sha').text()).toBe('sha-one')

    await wrapper.setProps({ nodes: makeNodes('sha-two') })
    await nextTick()

    // Same status, same epoch, same geometry — only the live detail changed.
    expect(vi.mocked(buildDagLayout).mock.calls.length).toBe(1)
    expect(wrapper.find('.slot-sha').text()).toBe('sha-two')
  })
})

/**
 * QC-002 — pinch midpoints must be viewport-local and the pinch→pan handoff must rebase on the
 * newest logical camera instead of the last committed one.
 */
describe('DagCanvas.vue — pinch anchoring and handoff (QC-002)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  function offsetViewport(wrapper: VueWrapper, left: number, top: number): void {
    const el = wrapper.find('.dag-viewport').element
    el.getBoundingClientRect = () => ({
      left,
      top,
      right: left + 960,
      bottom: top + 600,
      width: 960,
      height: 600,
      x: left,
      y: top,
      toJSON: () => ({})
    })
  }

  it('keeps the world point under the fingers in an inset viewport', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const viewport = wrapper.find('.dag-viewport')
    offsetViewport(wrapper, 100, 50)

    // Client coords (200,100) & (300,100) are viewport-local (100,50) & (200,50).
    pointer(viewport.element, 'pointerdown', { pointerId: 71, clientX: 200, clientY: 100 })
    pointer(viewport.element, 'pointerdown', { pointerId: 72, clientX: 300, clientY: 100 })
    pointer(window, 'pointermove', { pointerId: 72, clientX: 400, clientY: 100 })
    await settle()

    const localMidX = (100 + 300) / 2
    const localMidY = 50
    // Before the pinch the camera is identity, so the anchored world point is the local midpoint.
    expect((localMidX - vm.panX) / vm.zoom).toBeCloseTo(150, 6)
    expect((localMidY - vm.panY) / vm.zoom).toBeCloseTo(50, 6)

    pointer(window, 'pointerup', { pointerId: 71 })
    pointer(window, 'pointerup', { pointerId: 72 })
  })

  it('hands off from pinch to pan without dropping the queued frame', async () => {
    const gesture = async (withHandoff: boolean): Promise<number> => {
      const wrapper = mountCanvas({ nodes: fanOutFixture() })
      const vm = vmOf(wrapper)
      const viewport = wrapper.find('.dag-viewport')
      const before = vm.panX
      pointer(viewport.element, 'pointerdown', { pointerId: 81, clientX: 100, clientY: 100 })
      pointer(viewport.element, 'pointerdown', { pointerId: 82, clientX: 200, clientY: 100 })
      pointer(window, 'pointermove', { pointerId: 82, clientX: 300, clientY: 100 })
      if (withHandoff) {
        // Lift one finger before the pinch commit runs, then keep dragging with the other.
        pointer(window, 'pointerup', { pointerId: 81 })
        pointer(window, 'pointermove', { pointerId: 82, clientX: 330, clientY: 100 })
      }
      await settle()
      pointer(window, 'pointerup', { pointerId: 81 })
      pointer(window, 'pointerup', { pointerId: 82 })
      await settle()
      return vm.panX - before
    }

    const pinchOnly = await gesture(false)
    const pinchThenDrag = await gesture(true)
    // The extra 30 px must be applied on top of the queued pinch camera, never instead of it.
    expect(pinchThenDrag - pinchOnly).toBeCloseTo(30, 6)
  })
})

/**
 * QC-003 — one camera commit per animation frame, and manual input interrupts the ease.
 */
describe('DagCanvas.vue — one camera commit per frame (QC-003)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('publishes exactly one commit for a burst of pan and pinch input in one frame', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const viewport = wrapper.find('.dag-viewport')
    const before = vm.cameraCommitCount
    const panBefore = vm.panX

    pointer(viewport.element, 'pointerdown', { pointerId: 91, clientX: 100, clientY: 100 })
    for (let i = 1; i <= 5; i++) {
      pointer(window, 'pointermove', { pointerId: 91, clientX: 100 + i * 9, clientY: 100 + i * 4 })
    }
    pointer(viewport.element, 'pointerdown', { pointerId: 92, clientX: 300, clientY: 100 })
    for (let i = 1; i <= 3; i++) {
      pointer(window, 'pointermove', { pointerId: 92, clientX: 300 + i * 20, clientY: 100 })
    }
    await settle()

    expect(vm.cameraCommitCount - before).toBe(1)
    expect(vm.panX).not.toBe(panBefore)

    const world = wrapper.find('.dag-world').element as HTMLElement
    expect(world.style.transform).toBe(
      `translate(${vm.panX}px, ${vm.panY}px) scale(${vm.zoom})`
    )

    pointer(window, 'pointercancel', { pointerId: 91 })
    pointer(window, 'pointercancel', { pointerId: 92 })
  })

  it('cancels a running camera animation as soon as manual input arrives', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const viewport = wrapper.find('.dag-viewport')

    vm.focusNode(MERGE, true)
    wheel(viewport.element, { deltaY: 600, x: 480, y: 300 })
    await settle()

    const zoomAfterWheel = vm.zoom
    expect(zoomAfterWheel).toBeLessThan(1)
    // A still running ease would stomp the wheel zoom back to 1 on the next animation frame.
    await settle()
    expect(vm.zoom).toBeCloseTo(zoomAfterWheel, 9)
  })
})

/**
 * QC-004 — a gesture that ever leaves the tap slop can never be promoted back to a tap.
 */
describe('DagCanvas.vue — tap suppression latches (QC-004)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('suppresses the trailing click after an out-and-back drag', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const target = card(wrapper, 'worker.source')

    pointer(target.element, 'pointerdown', { pointerId: 101, clientX: 100, clientY: 100 })
    pointer(window, 'pointermove', { pointerId: 101, clientX: 120, clientY: 100 })
    pointer(window, 'pointermove', { pointerId: 101, clientX: 102, clientY: 100 })
    pointer(window, 'pointerup', { pointerId: 101, clientX: 102, clientY: 100 })
    target.element.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await settle()

    expect(wrapper.emitted('focus-node')).toBeUndefined()
    expect(wrapper.emitted('toggle-expand')).toBeUndefined()
  })

  it('still treats a true tap as a tap', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const target = card(wrapper, 'worker.source')

    pointer(target.element, 'pointerdown', { pointerId: 102, clientX: 100, clientY: 100 })
    pointer(window, 'pointerup', { pointerId: 102, clientX: 100, clientY: 100 })
    target.element.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await settle()

    expect(wrapper.emitted('focus-node')).toEqual([['worker.source']])
    expect(wrapper.emitted('toggle-expand')).toEqual([['worker.source']])
  })
})

/**
 * QC-005 — the docked panel must survive a viewport shrink, the viewport rectangle must be the
 * true camera∩world intersection, and the thumbnail must track a drag.
 */
describe('DagCanvas.vue — minimap resize and visible extents (QC-005)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('re-clamps the panel when the viewport shrinks under it', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const panel = wrapper.find('.dag-minimap-panel')
    const handle = wrapper.find('[data-testid="dag-minimap-drag-handle"]')

    pointer(handle.element, 'pointerdown', { pointerId: 111, clientX: 900, clientY: 560 })
    pointer(window, 'pointermove', { pointerId: 111, clientX: 5900, clientY: 5560 })
    await settle()
    expect((panel.element as HTMLElement).style.left).toBe('724px')
    pointer(window, 'pointerup', { pointerId: 111 })

    const viewportEl = wrapper.find('.dag-viewport').element
    Object.defineProperty(viewportEl, 'clientWidth', { configurable: true, value: 600 })
    Object.defineProperty(viewportEl, 'clientHeight', { configurable: true, value: 420 })
    window.dispatchEvent(new Event('resize'))
    await settle()

    expect((panel.element as HTMLElement).style.left).toBe(`${600 - 228 - 8}px`)
    expect((panel.element as HTMLElement).style.top).toBe(`${420 - 144 - 8}px`)
  })

  it('clips the minimap viewport rect to the visible world area', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const viewport = wrapper.find('.dag-viewport')
    const world = buildDagLayout(fanOutFixture())

    // Pan right by 100 px: the camera exposes empty world margin on the left.
    pointer(viewport.element, 'pointerdown', { pointerId: 121, clientX: 0, clientY: 0 })
    pointer(window, 'pointermove', { pointerId: 121, clientX: 100, clientY: 0 })
    await settle()
    expect(vm.panX).toBe(100)

    const rect = wrapper.find('.dag-minimap-viewport-rect')
    expect(Number(rect.attributes('x'))).toBeCloseTo(0, 6)
    expect(Number(rect.attributes('width'))).toBeCloseTo(860, 6)
    expect(Number(rect.attributes('height'))).toBeCloseTo(Math.min(600, world.worldHeight), 6)

    pointer(window, 'pointerup', { pointerId: 121 })
  })

  it('navigates continuously while dragging inside the thumbnail', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const minimap = wrapper.find('[data-testid="dag-minimap"]')

    pointer(minimap.element, 'pointerdown', { pointerId: 131, clientX: 20, clientY: 20 })
    await settle()
    const afterPress = vm.panX

    pointer(window, 'pointermove', { pointerId: 131, clientX: 200, clientY: 100 })
    await settle()
    expect(vm.panX).not.toBe(afterPress)

    pointer(window, 'pointerup', { pointerId: 131 })
  })
})

/**
 * QC-006 — camera-only updates must never re-enter the render function, so a pan/zoom frame stays
 * O(1) regardless of node and edge count.
 */
describe('DagCanvas.vue — camera updates stay off the render path (QC-006)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  function renderTree(wrapper: VueWrapper): unknown {
    return (wrapper.vm as unknown as { $: { subTree: unknown } }).$.subTree
  }

  // Identity comparison only: diffing two full vnode trees on failure costs gigabytes.
  function assertSameTree(wrapper: VueWrapper, before: unknown, label: string): void {
    expect(renderTree(wrapper) === before, `${label} must not re-render the graph`).toBe(true)
  }

  it('publishes a wheel burst without re-rendering the graph', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const viewport = wrapper.find('.dag-viewport')
    const world = wrapper.find('.dag-world').element as HTMLElement
    const label = wrapper.find('[data-testid="dag-zoom-value"]').element as HTMLElement
    const minimapRect = wrapper.find('.dag-minimap-viewport-rect').element
    const cardEl = card(wrapper, MERGE).element
    const treeBefore = renderTree(wrapper)

    for (let i = 0; i < 6; i++) {
      wheel(viewport.element, { deltaY: 120, x: 480, y: 300 })
    }
    await settle()

    assertSameTree(wrapper, treeBefore, 'a camera-only wheel burst')
    expect(world.style.transform).toBe(
      `translate(${vm.panX}px, ${vm.panY}px) scale(${vm.zoom})`
    )
    expect(world.classList.contains('lod-far')).toBe(true)
    expect(label.textContent).toBe(`${Math.round(vm.zoom * 100)}%`)
    expect(Number(minimapRect.getAttribute('width'))).toBeGreaterThan(0)
    expect(card(wrapper, MERGE).element).toBe(cardEl)
  })

  it('pans and fits without re-rendering the graph', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const viewport = wrapper.find('.dag-viewport')
    const treeBefore = renderTree(wrapper)

    pointer(viewport.element, 'pointerdown', { pointerId: 141, clientX: 100, clientY: 100 })
    pointer(window, 'pointermove', { pointerId: 141, clientX: 260, clientY: 180 })
    await settle()
    pointer(window, 'pointerup', { pointerId: 141 })
    assertSameTree(wrapper, treeBefore, 'a camera-only pan')

    vm.fitGraph(false)
    await nextTick()
    assertSameTree(wrapper, treeBefore, 'fitGraph')
    expect((wrapper.find('.dag-world').element as HTMLElement).style.transform).toBe(
      `translate(${vm.panX}px, ${vm.panY}px) scale(${vm.zoom})`
    )
  })
})

describe('DagCanvas.vue — camera animation keeps the compositor promotion (QC-007)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  function sleeping(ms: number): Promise<void> {
    return new Promise<void>((resolve) => setTimeout(resolve, ms))
  }

  function world(wrapper: VueWrapper): HTMLElement {
    return wrapper.find('.dag-world').element as HTMLElement
  }

  it('keeps .interacting for the whole programmatic ease and drops it on completion', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)

    vm.focusNode(MERGE, true)
    await sleeping(240)

    // Past the 180 ms pointer-idle window but still inside the 380 ms ease.
    expect(world(wrapper).classList.contains('interacting')).toBe(true)

    await sleeping(260)
    expect(world(wrapper).classList.contains('interacting')).toBe(false)
  })

  it('drops .interacting when manual input cancels the ease', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const viewport = wrapper.find('.dag-viewport')

    vm.focusNode(MERGE, true)
    await sleeping(120)
    expect(world(wrapper).classList.contains('interacting')).toBe(true)

    wheel(viewport.element, { deltaY: 120, x: 480, y: 300 })
    await sleeping(320)
    expect(world(wrapper).classList.contains('interacting')).toBe(false)
  })
})
describe('DagCanvas.vue — cancel demotes the animation promotion (QC-008)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  function world(wrapper: VueWrapper): HTMLElement {
    return wrapper.find('.dag-world').element as HTMLElement
  }

  it('drops .interacting as soon as the minimap drag handle cancels an early ease', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)

    vm.focusNode(MERGE, true)
    await sleep(120)
    expect(world(wrapper).classList.contains('interacting')).toBe(true)

    // The title-bar drag cancels the ease without moving the camera at all, so the promotion must
    // be gone immediately instead of surviving on the 180 ms idle timer.
    pointer(wrapper.find('[data-testid="dag-minimap-drag-handle"]').element, 'pointerdown', {
      pointerId: 91,
      clientX: 800,
      clientY: 500
    })
    await nextTick()
    expect(world(wrapper).classList.contains('interacting')).toBe(false)
    expect(vm.cameraCommitCount).toBeGreaterThan(0)
  })

  it('keeps the promotion for real pan input during an ease and clears it on idle', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const viewport = wrapper.find('.dag-viewport')

    vm.focusNode(MERGE, true)
    await sleep(60)
    pointer(viewport.element, 'pointerdown', { pointerId: 92, clientX: 100, clientY: 100 })
    pointer(window, 'pointermove', { pointerId: 92, clientX: 140, clientY: 130 })
    await settle()
    expect(world(wrapper).classList.contains('interacting')).toBe(true)

    pointer(window, 'pointerup', { pointerId: 92 })
    await sleep(260)
    expect(world(wrapper).classList.contains('interacting')).toBe(false)
  })
})

describe('DagCanvas.vue — one frame publisher for manual and animated input (QC-009)', () => {
  // The camera ease reads `performance.now()` and drives itself through `requestAnimationFrame`.
  // Both are replaced with a manual clock/frame queue here so the assertions never depend on the
  // real-clock frame pacing that made this spec flake (QC-009).
  const CAMERA_ANIM_MS = 380
  const FRAME_MS = 16

  let clock = 0
  let nextHandle = 0
  let frameQueue = new Map<number, FrameRequestCallback>()
  let originalRaf: typeof window.requestAnimationFrame
  let originalCancelRaf: typeof window.cancelAnimationFrame
  let nowSpy: ReturnType<typeof vi.spyOn>

  beforeEach(() => {
    vi.clearAllMocks()
    clock = 0
    nextHandle = 0
    frameQueue = new Map()
    originalRaf = window.requestAnimationFrame
    originalCancelRaf = window.cancelAnimationFrame
    window.requestAnimationFrame = ((cb: FrameRequestCallback) => {
      nextHandle += 1
      frameQueue.set(nextHandle, cb)
      return nextHandle
    }) as typeof window.requestAnimationFrame
    window.cancelAnimationFrame = ((handle: number) => {
      frameQueue.delete(handle)
    }) as typeof window.cancelAnimationFrame
    nowSpy = vi.spyOn(performance, 'now').mockImplementation(() => clock)
  })

  afterEach(() => {
    nowSpy.mockRestore()
    window.requestAnimationFrame = originalRaf
    window.cancelAnimationFrame = originalCancelRaf
  })

  /** Advance the manual clock and run exactly the frames that were queued before it advanced. */
  async function tick(deltaMs: number): Promise<void> {
    clock += deltaMs
    const due = [...frameQueue.values()]
    frameQueue.clear()
    for (const cb of due) cb(clock)
    await nextTick()
  }

  function easeAt(elapsedMs: number): number {
    return 1 - Math.pow(1 - Math.min(1, elapsedMs / CAMERA_ANIM_MS), 3)
  }

  it('starts an ease from the queued manual move and commits once for the frame', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)
    const viewport = wrapper.find('.dag-viewport')

    pointer(viewport.element, 'pointerdown', { pointerId: 201, clientX: 100, clientY: 100 })
    pointer(window, 'pointermove', { pointerId: 201, clientX: 260, clientY: 100 })
    expect(vm.panX).toBe(0)

    const before = vm.cameraCommitCount
    vm.focusNode(MERGE, true)
    await tick(FRAME_MS)

    // One queued frame ran (the stale pointer flush plus the first ease step) and it published once.
    expect(vm.cameraCommitCount - before).toBe(1)
    const firstFramePan = vm.panX
    // The ease interpolates from the pointer's logical camera (panX 160), not the stale committed 0.
    expect(firstFramePan).toBeGreaterThan(0)

    // Drain the rest of the ease with fixed 16 ms frames and read the exact target it settles on.
    let elapsed = FRAME_MS
    while (elapsed < CAMERA_ANIM_MS) {
      elapsed += FRAME_MS
      await tick(FRAME_MS)
    }
    const settledPan = vm.panX
    expect(frameQueue.size).toBe(0)

    // The first published frame is the exact cubic ease value on the manual clock, which is what
    // makes this assertion deterministic instead of racing the real rAF scheduler.
    expect(firstFramePan).toBeCloseTo(160 + (settledPan - 160) * easeAt(FRAME_MS), 6)
  })
})

describe('DagCanvas.vue — the docked panel height follows the collapse state (QC-010)', () => {
  const originalInnerWidth = window.innerWidth

  beforeEach(() => {
    vi.clearAllMocks()
  })

  afterEach(() => {
    Object.defineProperty(window, 'innerWidth', {
      configurable: true,
      writable: true,
      value: originalInnerWidth
    })
  })

  function panelTop(wrapper: VueWrapper): string {
    const style = wrapper.find('.dag-minimap-panel').attributes('style') ?? ''
    const match = /top:\s*(-?\d+)px/.exec(style)
    expect(match, `expected a docked top in ${style}`).not.toBeNull()
    return match![1]
  }

  it('re-docks flush with the bottom-right inset when collapsed', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const style = wrapper.find('.dag-minimap-panel').attributes('style') ?? ''
    expect(style).toContain('left: 716px')
    expect(panelTop(wrapper)).toBe('440') // 600 - (116 + 28) - 16

    await wrapper.find('[data-testid="dag-minimap-toggle"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="dag-minimap"]').exists()).toBe(false)
    expect(panelTop(wrapper)).toBe('556') // 600 - 28 - 16
  })

  it('starts collapsed and correctly docked on a narrow viewport', async () => {
    Object.defineProperty(window, 'innerWidth', {
      configurable: true,
      writable: true,
      value: 600
    })
    const wrapper = mountCanvas({ nodes: fanOutFixture() })

    expect(wrapper.find('[data-testid="dag-minimap"]').exists()).toBe(false)
    expect(panelTop(wrapper)).toBe('556')
  })
})

describe('DagCanvas.vue — remaining contract branches (QC-011)', () => {
  const originalInnerWidth = window.innerWidth
  const originalVisibility = Object.getOwnPropertyDescriptor(document, 'visibilityState')

  beforeEach(() => {
    vi.clearAllMocks()
  })

  afterEach(() => {
    Object.defineProperty(window, 'innerWidth', {
      configurable: true,
      writable: true,
      value: originalInnerWidth
    })
    if (originalVisibility) {
      Object.defineProperty(document, 'visibilityState', originalVisibility)
    }
  })

  it('drives the per-card expand/collapse and #URL controls', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const source = card(wrapper, 'worker.source')

    await source.find('[data-testid="dag-node-expand-toggle"]').trigger('click')
    expect(wrapper.emitted('toggle-expand')).toEqual([['worker.source']])
    expect(wrapper.emitted('focus-node')).toBeUndefined()

    await source.find('[data-testid="dag-node-share"]').trigger('click')
    expect(wrapper.emitted('share-node-url')).toEqual([['worker.source']])
    expect(wrapper.emitted('focus-node')).toBeUndefined()

    const compound = card(wrapper, COMPOUND_ID)
    await compound.find('[data-testid="dag-compound-expand"]').trigger('click')
    expect(wrapper.emitted('toggle-unfold-groups')).toHaveLength(1)
  })

  it('drives the zoom bar controls', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)

    await wrapper.find('[data-testid="dag-zoom-out"]').trigger('click')
    await settle()
    expect(vm.zoom).toBeLessThan(1)

    const zoomedOut = vm.zoom
    await wrapper.find('[data-testid="dag-zoom-in"]').trigger('click')
    await settle()
    expect(vm.zoom).toBeGreaterThan(zoomedOut)

    await wrapper.find('[data-testid="dag-zoom-reset"]').trigger('click')
    await settle()
    expect(vm.zoom).toBe(1)

    await wrapper.find('[data-testid="dag-zoom-fit"]').trigger('click')
    await settle()
    expect(vm.zoom).toBeGreaterThanOrEqual(0.18)
    expect(vm.zoom).toBeLessThanOrEqual(1.85)
    expect(vm.panX).not.toBe(0)
  })

  it('treats Meta like Ctrl on the wheel over .custom-scroll', async () => {
    const wrapper = mountCanvas(
      { nodes: fanOutFixture(), expandedNodeAddrs: new Set(['worker.source']) },
      { expanded: '<div class="custom-scroll"><div class="inner">logs</div></div>' }
    )
    const vm = vmOf(wrapper)
    const inner = wrapper.find('.custom-scroll .inner')

    const meta = wheel(inner.element, { deltaY: 240, x: 200, y: 200, metaKey: true })
    await settle()
    expect(meta.defaultPrevented).toBe(true)
    expect(vm.zoom).toBeLessThan(1)
  })

  it('isolates gestures and clicks inside the expanded slot body', async () => {
    const wrapper = mountCanvas(
      { nodes: fanOutFixture(), expandedNodeAddrs: new Set(['worker.source']) },
      { expanded: '<div class="custom-scroll"><div class="inner">logs</div></div>' }
    )
    const vm = vmOf(wrapper)
    const body = wrapper.find('.dag-card-expanded-body')
    expect(body.exists()).toBe(true)
    const before = { panX: vm.panX, panY: vm.panY, zoom: vm.zoom }

    pointer(body.element, 'pointerdown', { pointerId: 301, clientX: 200, clientY: 200 })
    pointer(window, 'pointermove', { pointerId: 301, clientX: 320, clientY: 280 })
    await settle()
    await body.trigger('click')
    pointer(window, 'pointerup', { pointerId: 301 })

    expect({ panX: vm.panX, panY: vm.panY, zoom: vm.zoom }).toEqual(before)
    expect(wrapper.emitted('focus-node')).toBeUndefined()
    expect(wrapper.emitted('toggle-expand')).toBeUndefined()
  })

  it('pauses animations through the .is-page-hidden visibility branch', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const viewport = wrapper.find('.dag-viewport')
    expect(viewport.classes()).not.toContain('is-page-hidden')

    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => 'hidden'
    })
    document.dispatchEvent(new Event('visibilitychange'))
    await nextTick()
    expect(wrapper.find('.dag-viewport').classes()).toContain('is-page-hidden')

    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => 'visible'
    })
    document.dispatchEvent(new Event('visibilitychange'))
    await nextTick()
    expect(wrapper.find('.dag-viewport').classes()).not.toContain('is-page-hidden')
  })

  it('tears the active ease down on unmount', async () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })
    const vm = vmOf(wrapper)

    vm.focusNode(MERGE, true)
    await sleep(80)
    const commitsBeforeUnmount = vm.cameraCommitCount
    expect(commitsBeforeUnmount).toBeGreaterThan(0)

    wrapper.unmount()
    await sleep(320)
    expect(vm.cameraCommitCount).toBe(commitsBeforeUnmount)
  })
})

/**
 * Issue #17 — edge states are classified from BOTH endpoints, arrowheads are `<polygon>` markers
 * (QC-001 counts `.dag-edges-static path`, so a marker `<path>` would corrupt that contract) and a
 * collapsed card is exactly three dense rows.
 */
describe('DagCanvas.vue — edge state classes, arrow markers and card density (issue #17)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  function edgePath(
    wrapper: VueWrapper,
    from: string,
    to: string
  ): { classes: string[]; markerEnd: string } | undefined {
    const layout = buildDagLayout(
      (wrapper.props() as CanvasProps).nodes,
      (wrapper.props() as CanvasProps).expandedNodeAddrs ?? new Set()
    )
    const edge = layout.edges.find((e) => e.sourceId === from && e.targetId === to)
    if (!edge) return undefined
    const svgClass = wrapper.findAll('.dag-edges-active path').some((p) => p.attributes('d') === edge.path)
      ? '.dag-edges-active path'
      : '.dag-edges-static path'
    const el = wrapper.findAll(svgClass).find((p) => p.attributes('d') === edge.path)
    if (!el) return undefined
    return { classes: el.classes(), markerEnd: el.attributes('marker-end') ?? '' }
  }

  it('derives the edge class from the source and target status', () => {
    const nodes: NodeRunSummary[] = [
      node('worker.a', { status: 'SUCCEEDED' }),
      node('worker.b', { status: 'SUCCEEDED', depends_on: ['worker.a'] }),
      node('worker.c', { status: 'PENDING', depends_on: ['worker.b'] }),
      node('worker.bad', { status: 'FAILED' }),
      node('worker.after-bad', { status: 'PENDING', depends_on: ['worker.bad'] }),
      node('worker.gate', { status: 'WAITING_HUMAN', depends_on: ['worker.c'] })
    ]
    const wrapper = mountCanvas({ nodes })

    expect(edgePath(wrapper, 'worker.a', 'worker.b')?.classes ?? []).toContain('edge-done')
    expect(edgePath(wrapper, 'worker.b', 'worker.c')?.classes ?? []).toContain('edge-pending')
    expect(edgePath(wrapper, 'worker.bad', 'worker.after-bad')?.classes ?? []).toContain(
      'edge-failed'
    )
    expect(edgePath(wrapper, 'worker.c', 'worker.gate')?.classes ?? []).toContain('edge-waiting')

    expect(edgePath(wrapper, 'worker.a', 'worker.b')?.markerEnd).toBe('url(#dag-arrow-done)')
    expect(edgePath(wrapper, 'worker.b', 'worker.c')?.markerEnd).toBe('url(#dag-arrow-pending)')
    expect(edgePath(wrapper, 'worker.bad', 'worker.after-bad')?.markerEnd).toBe(
      'url(#dag-arrow-failed)'
    )
    expect(edgePath(wrapper, 'worker.c', 'worker.gate')?.markerEnd).toBe(
      'url(#dag-arrow-waiting)'
    )
  })

  it('paints the reconciled rules the shared classifier owns, not a canvas-local copy', () => {
    const nodes: NodeRunSummary[] = [
      // A producer that has not started cannot have delivered the artifact, so the edge stays
      // pending even though the consumer already reports SUCCEEDED.
      node('worker.pending-producer', { status: 'PENDING' }),
      node('worker.succeeded-consumer', {
        status: 'SUCCEEDED',
        depends_on: ['worker.pending-producer']
      }),
      // Only a failed consumer poisons the edge; a FALLBACK_TRIGGERED producer is a lane change.
      node('worker.fell-back', { status: 'FALLBACK_TRIGGERED' }),
      node('worker.after-fallback', { status: 'PENDING', depends_on: ['worker.fell-back'] })
    ]
    const wrapper = mountCanvas({ nodes })

    expect(
      edgePath(wrapper, 'worker.pending-producer', 'worker.succeeded-consumer')?.classes ?? []
    ).toContain('edge-pending')
    expect(edgePath(wrapper, 'worker.fell-back', 'worker.after-fallback')?.classes ?? []).toContain(
      'edge-pending'
    )
  })

  it('keeps every arrowhead inside <marker> as a polygon, never a path', () => {
    const wrapper = mountCanvas({ nodes: fanOutFixture() })

    const staticMarkers = wrapper.findAll('.dag-edges-static marker')
    expect(staticMarkers.length).toBeGreaterThanOrEqual(4)
    expect(wrapper.findAll('.dag-edges-static marker polygon').length).toBeGreaterThanOrEqual(4)
    // QC-001 counts `.dag-edges-static path`; a marker path would be counted as a graph edge.
    expect(wrapper.findAll('.dag-edges-static marker path')).toHaveLength(0)

    const activeSvg = wrapper.find('.dag-edges-active')
    expect(activeSvg.findAll('marker polygon').length).toBeGreaterThanOrEqual(1)
    expect(activeSvg.findAll('marker path')).toHaveLength(0)
    expect(
      wrapper
        .findAll('.dag-edges-active path')
        .every((p) => (p.attributes('marker-end') ?? '').startsWith('url(#dag-arrow-'))
    ).toBe(true)
  })

  it('renders a three-row collapsed card with a status border class and a summary line', () => {
    const wrapper = mountCanvas({
      nodes: [
        node('worker.done', { commit_sha: 'abcdef1234567' }),
        node('worker.broken', { status: 'FAILED', error_message: 'boom: test failed' }),
        node('worker.todo', { status: 'PENDING', depends_on: ['worker.done'] })
      ]
    })

    const done = card(wrapper, 'worker.done')
    expect(done.classes()).toContain('card-status-SUCCEEDED')
    expect(done.find('.dag-card-head').exists()).toBe(true)
    expect(done.find('.dag-card-head .status-dot').exists()).toBe(true)
    // The label is the address tail (the HCL node name); the full address stays in the tooltip.
    expect(done.find('.dag-card-title-row .node-title').text()).toBe('done')
    expect(done.find('.dag-card-title-row .node-title').attributes('title')).toBe('worker.done')
    expect(done.find('.dag-card-title-row .node-meta-tag').text()).toBe('abcdef1')
    expect(done.find('.dag-card-title-row .node-meta-tag').classes()).toContain('mono')
    const doneSummary = done.find('[data-testid="dag-node-summary"]')
    expect(doneSummary.exists()).toBe(true)
    expect(done.find('.dag-card-foot .status-badge').text()).toBe('SUCCEEDED')
    // Still exactly one epoch badge, rendering `e0` literally when that is the epoch.
    expect(done.findAll('.epoch-badge')).toHaveLength(1)

    const broken = card(wrapper, 'worker.broken')
    expect(broken.classes()).toContain('card-status-FAILED')
    const brokenSummary = broken.find('[data-testid="dag-node-summary"]')
    expect(brokenSummary.text()).toContain('boom')
    expect(brokenSummary.classes()).toContain('tone-error')

    const todo = card(wrapper, 'worker.todo')
    expect(todo.classes()).toContain('card-status-PENDING')
    expect(todo.find('[data-testid="dag-node-summary"]').text()).toContain('worker.done')
  })

  it('labels serialized_worker fan-out as 串行实例 and dynamic_worker as 并行实例 (issue #31)', () => {
    const wrapper = mountCanvas({
      nodes: [
        node('serialized_worker.serial', {
          kind: 'serialized_worker',
          status: 'RUNNING',
          dynamic_keys: ['alpha', 'beta', 'gamma']
        }),
        node('dynamic_worker.parallel', {
          kind: 'dynamic_worker',
          status: 'RUNNING',
          dynamic_keys: ['one', 'two']
        })
      ]
    })

    const serialSummary = card(wrapper, 'serialized_worker.serial').find(
      '[data-testid="dag-node-summary"]'
    )
    expect(serialSummary.text()).toContain('串行实例: 3')
    expect(serialSummary.text()).not.toContain('并行实例')
    expect(serialSummary.classes()).toContain('tone-muted')

    const parallelSummary = card(wrapper, 'dynamic_worker.parallel').find(
      '[data-testid="dag-node-summary"]'
    )
    expect(parallelSummary.text()).toContain('并行实例: 2')
    expect(parallelSummary.text()).not.toContain('串行实例')
  })
})

describe('DagCanvas module badges and expanded revisions (issue #17b)', () => {
  it('renders a module badge only for namespaced nodes', () => {
    const wrapper = mountCanvas({
      nodes: [
        node('worker.plain'),
        node('dynamic_worker.fanout2', { kind: 'dynamic_worker' }),
        node('module.webui.worker.dag_canvas_view')
      ]
    })

    expect(card(wrapper, 'worker.plain').find('.mod-badge').exists()).toBe(false)
    expect(card(wrapper, 'dynamic_worker.fanout2').find('.mod-badge').exists()).toBe(false)

    const mod = card(wrapper, 'module.webui.worker.dag_canvas_view').find('.mod-badge')
    expect(mod.exists()).toBe(true)
    expect(mod.text()).toBe('module.webui')
    expect(card(wrapper, 'module.webui.worker.dag_canvas_view').find('.node-title').text()).toBe(
      'dag_canvas_view'
    )
    wrapper.unmount()
  })

  it('re-renders the expanded slot when the node revision bumps', async () => {
    let renders = 0
    const wrapper = mount(DagCanvas, {
      props: {
        nodes: [node('worker.a'), node('worker.b')],
        expandedNodeAddrs: new Set(['worker.a'])
      } as never,
      slots: {
        expanded: () => {
          renders += 1
          return h('div', { class: 'rev-probe' }, `rev-${renders}`)
        }
      }
    })
    await nextTick()
    const before = wrapper.find('.rev-probe').text()
    expect(before).toMatch(/^rev-\d+$/)

    await wrapper.setProps({ expandedRevisions: { 'worker.a': 1 } } as never)
    await nextTick()

    expect(wrapper.find('.rev-probe').text()).not.toBe(before)
    expect(wrapper.findAll('.rev-probe')).toHaveLength(1)
    wrapper.unmount()
  })
})
