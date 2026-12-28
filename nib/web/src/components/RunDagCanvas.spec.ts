import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import type { ExecutorSchema, TopologyEdge, TopologyNode } from '../api/types'
import { layoutDag } from '../lib/dagLayout'
import RunDagCanvas from './RunDagCanvas.vue'

const nodes: TopologyNode[] = [
  { task_id: 't1', display_name: 'Real work', status: 'RUNNING', planned: false, ready: true, executor: 'local' },
  { task_id: 't2', display_name: 'Planned work', status: 'PLANNED', planned: true },
  { task_id: 't3', display_name: 'Blocked work', status: 'WAITING_HUMAN', planned: false, executor: 'local' },
]
const edges: TopologyEdge[] = [
  { from: 't1', to: 't2', edge_kind: 'scheduling', condition: 'on_ready' },
  { from: 't2', to: 't3', edge_kind: 'logical' },
]

function mountCanvas(props: Partial<InstanceType<typeof RunDagCanvas>['$props']> = {}) {
  const canvas = mount(RunDagCanvas, { attachTo: document.body, props: { runId: 'r1', nodes, edges, ...props } })
  onTestFinished(() => { if (canvas.exists()) canvas.unmount() })
  return canvas
}

type Canvas = ReturnType<typeof mountCanvas>

function size(width: number, height: number) {
  vi.spyOn(Element.prototype, 'clientWidth', 'get').mockReturnValue(width)
  vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(height)
}

function button(canvas: Canvas, accessibleName: RegExp) {
  const found = canvas.findAll('button').find((item) =>
    accessibleName.test(item.attributes('aria-label') ?? item.text().trim()))
  expect(found, String(accessibleName)).toBeDefined()
  return found!
}

function card(canvas: Canvas, title: string) {
  const found = canvas.findAll<HTMLElement>('[data-node-card]').find((item) => item.text().includes(title))
  expect(found, title).toBeDefined()
  return found!
}

function viewport(canvas: Canvas) {
  const root: Element = canvas.element
  const layer = [...root.querySelectorAll<HTMLElement>('[style]')].find((el) =>
    el.style.transform.includes('scale(') || el.style.transform.includes('matrix('))
  expect(layer, 'the shared pan/zoom layer').toBeDefined()
  return { el: layer!.parentElement!, transform: layer!.style.transform }
}

function pointer(target: EventTarget, type: string, x: number, y: number) {
  target.dispatchEvent(Object.assign(new MouseEvent(type, { bubbles: true, button: 0, clientX: x, clientY: y }),
    { pointerId: 1, isPrimary: true }))
}

async function drag(target: EventTarget) {
  pointer(target, 'pointerdown', 15, 25)
  pointer(window, 'pointermove', 85, 75)
  pointer(window, 'pointerup', 85, 75)
  await nextTick()
}

async function wheel(canvas: Canvas, deltaY: number, count: number) {
  const { el } = viewport(canvas)
  for (let i = 0; i < count; i++) {
    const event = new WheelEvent('wheel', { bubbles: true, cancelable: true, clientX: 75, clientY: 95, deltaY })
    el.dispatchEvent(event)
    expect(event.defaultPrevented).toBe(true)
  }
  await nextTick()
}

function scalePercent(canvas: Canvas, percent: number) {
  expect(canvas.text()).toMatch(new RegExp(`(?:^|[^0-9])${percent}%`))
}

describe('RunDagCanvas', () => {
  it('pans in blank space, clamps wheel zoom, and supports Fit and Reset', async () => {
    size(540, 320)
    const canvas = mountCanvas()
    await nextTick()
    await button(canvas, /fit to view/i).trigger('click')
    const fit = viewport(canvas).transform
    await drag(viewport(canvas).el)
    expect(viewport(canvas).transform).not.toBe(fit)
    await wheel(canvas, -100, 80)
    scalePercent(canvas, 250)
    await wheel(canvas, 100, 100)
    scalePercent(canvas, 25)
    await button(canvas, /fit to view/i).trigger('click')
    expect(viewport(canvas).transform).toBe(fit)
    await button(canvas, /reset/i).trigger('click')
    scalePercent(canvas, 100)
    const reset = viewport(canvas).transform
    expect(reset).not.toBe(fit)
    await button(canvas, /zoom in|^[+]$/i).trigger('click')
    expect(viewport(canvas).transform).not.toBe(reset)
    const zoomedIn = viewport(canvas).transform
    await button(canvas, /zoom out|^[-−]$/i).trigger('click')
    expect(viewport(canvas).transform).not.toBe(zoomedIn)
  })

  it('falls back to the reset transform when fitting a zero-sized viewport or an empty graph', async () => {
    size(0, 0)
    const canvas = mountCanvas()
    await button(canvas, /reset/i).trigger('click')
    const reset = viewport(canvas).transform
    expect(reset).not.toMatch(/NaN|Infinity/)
    await wheel(canvas, -100, 2)
    expect(viewport(canvas).transform).not.toBe(reset)
    await button(canvas, /fit to view/i).trigger('click')
    expect(viewport(canvas).transform).toBe(reset)
    scalePercent(canvas, 100)
    size(720, 420)
    await canvas.setProps({ nodes: [], edges: [] })
    await button(canvas, /fit to view/i).trigger('click')
    expect(viewport(canvas).transform).toBe(reset)
    scalePercent(canvas, 100)
  })

  it('ignores pan gestures starting on a card or its descendants', async () => {
    size(720, 420)
    const canvas = mountCanvas()
    await nextTick()
    const { el, transform } = viewport(canvas)
    const real = card(canvas, 'Real work').element
    expect(real.firstElementChild).not.toBeNull()
    await drag(real)
    await drag(real.firstElementChild!)
    expect(viewport(canvas).transform).toBe(transform)
    await drag(el)
    expect(viewport(canvas).transform).not.toBe(transform)
  })

  it('fits once per run even if the next run starts empty and preserves same-run viewport edits', async () => {
    size(540, 320)
    const manualFit = async (referenceNodes: TopologyNode[], referenceEdges: TopologyEdge[]) => {
      const reference = mountCanvas({ nodes: referenceNodes, edges: referenceEdges })
      await nextTick()
      await button(reference, /reset/i).trigger('click')
      const reset = viewport(reference).transform
      await button(reference, /fit to view/i).trigger('click')
      const fitted = viewport(reference).transform
      expect(fitted).not.toBe(reset)
      return fitted
    }
    const narrowerGraph = { nodes: nodes.slice(0, 2), edges: edges.slice(0, 1) }
    const firstFit = await manualFit(nodes, edges)
    const secondFit = await manualFit(narrowerGraph.nodes, narrowerGraph.edges)
    expect(secondFit).not.toBe(firstFit)

    const canvas = mountCanvas({ nodes: [], edges: [] })
    await canvas.setProps({ nodes, edges })
    expect(viewport(canvas).transform).toBe(firstFit)
    await drag(viewport(canvas).el)
    const panned = viewport(canvas).transform
    expect(panned).not.toBe(firstFit)
    await canvas.setProps({
      nodes: [...nodes, { task_id: 't4', status: 'PLANNED', planned: true }],
      edges: [...edges, { from: 't3', to: 't4', edge_kind: 'logical' }],
    })
    expect(viewport(canvas).transform).toBe(panned)

    await canvas.setProps({ runId: 'r2', nodes: [], edges: [] })
    await canvas.setProps(narrowerGraph)
    expect(viewport(canvas).transform).toBe(secondFit)
  })

  it('renders solid scheduling arrows with a condition and dashed logical edges', async () => {
    const canvas = mountCanvas()
    await nextTick()
    const dashed = canvas.findAll('svg path[stroke-dasharray]').filter((path) => path.attributes('stroke-dasharray') === '6 4')
    const solid = canvas.findAll('svg path[marker-end]').filter((path) => !path.attributes('stroke-dasharray'))
    expect(dashed).toHaveLength(1)
    expect(solid).toHaveLength(1)
    expect(solid[0].attributes('marker-end')).toMatch(/^url[(]#.+[)]$/)
    expect(canvas.get('svg').text()).toContain('on_ready')
  })

  it('distinguishes planned and real cards and renders an undimmed waiting-human alert', async () => {
    const canvas = mountCanvas()
    await nextTick()
    const planned = card(canvas, 'Planned work')
    const real = card(canvas, 'Real work')
    const waiting = card(canvas, 'Blocked work')
    expect(planned.text()).toContain('PLANNED')
    expect(getComputedStyle(planned.element).borderTopStyle).toBe('dashed')
    expect(getComputedStyle(real.element).borderTopStyle).toBe('solid')
    expect(real.text()).toContain('Ready')
    expect(waiting.text()).toContain('WAITING_HUMAN')
    const normalStyle = getComputedStyle(real.element)
    const alertStyle = getComputedStyle(waiting.element)
    const ring = (style: CSSStyleDeclaration) => [style.boxShadow, style.outlineStyle, style.outlineColor]
    expect(ring(alertStyle)).not.toEqual(ring(normalStyle))
    expect(alertStyle.opacity || '1').toBe('1')
    expect(alertStyle.filter || 'none').toMatch(/^(none|brightness[(](1|100%)[)])$/)
  })

  it('emits the task ID once for click, Enter, and Space, and ignores unrelated keys', async () => {
    const canvas = mountCanvas()
    const real = card(canvas, 'Real work')
    expect(real.element.tabIndex).toBeGreaterThanOrEqual(0)
    await real.trigger('keydown', { key: 'Escape' })
    expect(canvas.emitted('select-task')).toBeUndefined()
    await real.trigger('click')
    await card(canvas, 'Planned work').trigger('keydown', { key: 'Enter', code: 'Enter' })
    await card(canvas, 'Blocked work').trigger('keydown', { key: ' ', code: 'Space' })
    expect(canvas.emitted('select-task')).toEqual([['t1'], ['t2'], ['t3']])
  })

  it('releases active pointer listeners when unmounted mid-drag', async () => {
    const add = vi.spyOn(window, 'addEventListener')
    const remove = vi.spyOn(window, 'removeEventListener')
    const canvas = mountCanvas()
    await nextTick()
    pointer(viewport(canvas).el, 'pointerdown', 15, 25)
    canvas.unmount()
    for (const type of ['pointermove', 'pointerup', 'pointercancel']) {
      const listeners = add.mock.calls.filter(([event]) => event === type).map(([, callback]) => callback)
      expect(listeners.length, type).toBeGreaterThan(0)
      for (const listener of listeners) {
        expect(remove.mock.calls.some(([event, callback]) => event === type && callback === listener), type).toBe(true)
      }
    }
  })

  it('keeps unique edge keys and only current SVG paths when colliding endpoint text changes', async () => {
    const collisionNodes: TopologyNode[] = ['0', 'a', 'a->b', 'b->c', 'c', 'x', 'y', 'z']
      .map((task_id) => ({ task_id, status: 'PLANNED', planned: true }))
    const makeEdges = (first: string, last: string): TopologyEdge[] => [
      { from: '0', to: first, edge_kind: 'logical' },
      { from: 'a', to: 'b->c', edge_kind: 'logical' },
      { from: 'a->b', to: 'c', edge_kind: 'logical' },
      { from: 'y', to: last, edge_kind: 'logical' },
    ]
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    try {
      const initialEdges = makeEdges('a', 'z')
      const canvas = mountCanvas({ nodes: collisionNodes, edges: initialEdges })
      await nextTick()
      const renderedPaths = () => canvas.findAll('path.dag-edge').map((path) => path.attributes('d')).sort()
      expect(renderedPaths()).toEqual(layoutDag(collisionNodes, initialEdges).edges.map((edge) => edge.path).sort())
      expect(new Set(layoutDag(collisionNodes, initialEdges).edges.map((edge) => edge.id)).size).toBe(4)
      const updatedEdges = makeEdges('c', 'x')
      await canvas.setProps({ edges: updatedEdges })
      expect(renderedPaths()).toEqual(layoutDag(collisionNodes, updatedEdges).edges.map((edge) => edge.path).sort())
      expect(canvas.findAll('path.dag-edge')).toHaveLength(4)
      expect(warn.mock.calls.some(([message]) => String(message).includes('Duplicate keys'))).toBe(false)
    } finally {
      warn.mockRestore()
    }
  })

  it('leaves unreached declared stages pending and colors them once a stage entry arrives', async () => {
    const stamp = '2026-01-02T00:00:00Z'
    const stageNode: TopologyNode = {
      task_id: 't1', planned: false, status: 'RUNNING', executor: 'local', task_kind: 'job',
      stage_snapshot: {
        task_id: 't1', generation: 1, attempt: 1, updated_at: stamp,
        stages: [{ stage_id: 'prepare', status: 'SUCCEEDED', updated_at: stamp }],
      },
    }
    const stageSchema: ExecutorSchema = {
      service: 'batch', executor: 'local', display_name: 'Batch',
      task_kinds: [{
        kind: 'job', display_name: 'Job',
        capabilities: { checkpoint: false, pause: false, decision: false, live_query: false, readiness: false },
        stages: [
          { id: 'prepare', label: 'Prepare', color: '#00ff00' },
          { id: 'run', label: 'Run', color: '#ff0000' },
        ],
      }],
    }
    const canvas = mountCanvas({
      nodes: [stageNode], edges: [], runService: 'batch',
      catalogIndex: new Map([['batch/local', stageSchema]]),
    })
    await nextTick()
    const stageDots = () => canvas.findAll<HTMLElement>('.stage-dot')
    expect(stageDots().map((dot) => dot.attributes('title'))).toEqual(['Prepare: SUCCEEDED', 'Run: PENDING'])
    expect(stageDots()[0].classes()).toContain('succeeded')
    expect(stageDots()[0].element.style.backgroundColor).not.toBe('')
    expect(stageDots()[1].classes()).toContain('pending')
    expect(stageDots()[1].element.style.backgroundColor).toBe('')
    await canvas.setProps({
      nodes: [{
        ...stageNode,
        stage_snapshot: {
          task_id: 't1', generation: 1, attempt: 1, updated_at: stamp,
          stages: [
            { stage_id: 'prepare', status: 'SUCCEEDED', updated_at: stamp },
            { stage_id: 'run', status: 'RUNNING', updated_at: stamp },
          ],
        },
      }],
    })
    expect(stageDots().map((dot) => dot.attributes('title'))).toEqual(['Prepare: SUCCEEDED', 'Run: RUNNING'])
    expect(stageDots()[1].classes()).toContain('running')
    expect(stageDots()[1].element.style.backgroundColor).not.toBe('')
  })

  it('keeps a back-edge condition label clear of every card and inside layout bounds', async () => {
    const downstream = 'a'.repeat(64)
    const upstream = 'b'.repeat(64)
    const regressionNodes: TopologyNode[] = [
      ...['0-plan', '1-plan', '2-plan'].map((task_id) => ({ task_id, planned: true, status: 'PLANNED' })),
      { task_id: downstream, display_name: 'Downstream', planned: false, status: 'WAITING_DEPS' },
      { task_id: upstream, display_name: 'Upstream', planned: false, status: 'RUNNING' },
    ]
    const regressionEdges: TopologyEdge[] = [
      { from: downstream, to: upstream, edge_kind: 'logical' },
      { from: upstream, to: downstream, edge_kind: 'scheduling', condition: 'on_succeeded' },
    ]
    const layout = layoutDag(regressionNodes, regressionEdges)
    const back = layout.edges.find((edge) => edge.from === upstream && edge.to === downstream)
    expect(back?.isBackEdge).toBe(true)

    const canvas = mountCanvas({ nodes: regressionNodes, edges: regressionEdges })
    await nextTick()
    const backPath = canvas.findAll('path.dag-edge').find((path) => path.attributes('d') === back!.path)
    expect(backPath?.classes()).toContain('back-edge')
    const label = canvas.find('text.dag-edge-label')
    expect(label.exists()).toBe(true)
    expect(label.text().trim()).toBe('on_succeeded')
    const x = Number(label.attributes('x'))
    const y = Number(label.attributes('y'))
    const svg = canvas.find('svg.dag-svg')
    expect(Number.isFinite(x) && Number.isFinite(y)).toBe(true)
    expect(x).toBeGreaterThanOrEqual(0)
    expect(y).toBeGreaterThanOrEqual(0)
    expect(x).toBeLessThanOrEqual(Number(svg.attributes('width')))
    expect(y).toBeLessThanOrEqual(Number(svg.attributes('height')))

    const cards = canvas.findAll<HTMLElement>('[data-node-card]')
    expect(cards).toHaveLength(regressionNodes.length)
    for (const card of cards) {
      const left = parseFloat(card.element.style.left)
      const top = parseFloat(card.element.style.top)
      const width = parseFloat(card.element.style.width)
      const height = parseFloat(card.element.style.height)
      const inside = left < x && x < left + width && top < y && y < top + height
      expect(inside, `on_succeeded label (${x}, ${y}) is under ${card.text()}`).toBe(false)
    }
  })
})
