import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import RunDetailView from '../views/RunDetailView.vue'
import { setApiToken } from '../api/client'

class MockWebSocket {
  static instances: MockWebSocket[] = []
  url: string
  protocols: string | string[] | undefined
  onopen: ((ev: Event) => void) | null = null
  onmessage: ((ev: MessageEvent) => void) | null = null
  onerror: ((ev: Event) => void) | null = null
  onclose: ((ev: CloseEvent) => void) | null = null
  close = vi.fn()

  constructor(url: string, protocols?: string | string[]) {
    this.url = url
    this.protocols = protocols
    MockWebSocket.instances.push(this)
  }

  emitOpen() {
    this.onopen?.(new Event('open'))
  }

  emitMessage(data: unknown) {
    this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(data) }))
  }
}

function logFrame(nodeAddr: string, text: string, timestamp: string) {
  return {
    topic: 'sofa-events',
    type: 'assistant_text',
    run_id: 'run-live',
    node_addr: nodeAddr,
    epoch: 1,
    timestamp,
    payload: {
      timestamp,
      run_id: 'run-live',
      node_addr: nodeAddr,
      epoch: 1,
      process_id: 'proc-1',
      kind: 'assistant_text',
      text
    }
  }
}

function jsonResponse(payload: unknown): Response {
  return {
    ok: true,
    status: 200,
    json: async () => payload,
    text: async () => JSON.stringify(payload)
  } as Response
}

describe('RunDetailView live log bucket reactivity', () => {
  const originalFetch = globalThis.fetch
  const originalWS = globalThis.WebSocket

  beforeEach(() => {
    MockWebSocket.instances = []
    window.sessionStorage.clear()
    window.localStorage.clear()
    globalThis.WebSocket = MockWebSocket as unknown as typeof WebSocket
    setApiToken('live-token')
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
    globalThis.WebSocket = originalWS
    vi.restoreAllMocks()
  })

  it('renders every separately flushed live batch for single-key and dual-key nodes', async () => {
    const nodes = [
      {
        address: 'worker.one',
        canonical_address: 'worker.one',
        kind: 'worker',
        status: 'RUNNING',
        current_epoch: 1
      },
      {
        address: 'worker.dual.addr',
        canonical_address: 'worker.dual.canon',
        kind: 'worker',
        status: 'RUNNING',
        current_epoch: 1
      }
    ]

    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.includes('/logs')) {
        return { ok: true, status: 200, text: async () => '' } as Response
      }
      const nodeMatch = url.match(/\/nodes\/([^/?]+)$/)
      if (nodeMatch && url.startsWith('/api/v1/runs/run-live/nodes/')) {
        const addr = decodeURIComponent(nodeMatch[1]!)
        const node = nodes.find((n) => n.canonical_address === addr || n.address === addr)!
        return jsonResponse({
          run_id: 'run-live',
          node_addr: addr,
          current_epoch: 1,
          status: 'RUNNING',
          manual_paused: false,
          summary: node,
          conversation: [],
          decision_cards: [],
          pending_unreplied_human_count: 0,
          artifacts: []
        })
      }
      if (url.startsWith('/api/v1/runs/run-live')) {
        return jsonResponse({
          run_id: 'run-live',
          namespace: 'default',
          status: 'RUNNING',
          manual_paused: false,
          created_at: '2026-12-02T09:59:00Z',
          updated_at: '2026-12-02T10:00:00Z',
          nodes
        })
      }
      return jsonResponse({})
    }) as unknown as typeof fetch

    const wrapper = mount(RunDetailView, { props: { runId: 'run-live' } })
    await flushPromises()

    const ws = MockWebSocket.instances[0]
    ws.emitOpen()

    // Single address key: the bucket array identity never changes, so a naive projection would
    // stop invalidating after the first batch.
    await wrapper.find('[data-node-addr="worker.one"]').trigger('click')
    await flushPromises()

    ws.emitMessage(logFrame('worker.one', 'single batch one', '2026-12-02T10:00:01Z'))
    await flushPromises()
    expect(wrapper.find('[data-testid="node-log-viewer"]').text()).toContain('single batch one')

    ws.emitMessage(logFrame('worker.one', 'single batch two', '2026-12-02T10:00:02Z'))
    await flushPromises()
    expect(wrapper.find('[data-testid="node-log-viewer"]').text()).toContain('single batch two')

    // Dual address key: live frames arrive on the raw address while the drawer is opened on the
    // canonical address, and both batches must still land.
    await wrapper.find('[data-node-addr="worker.dual.canon"]').trigger('click')
    await flushPromises()

    ws.emitMessage(logFrame('worker.dual.addr', 'dual batch one', '2026-12-02T10:00:03Z'))
    await flushPromises()
    expect(wrapper.find('[data-testid="node-log-viewer"]').text()).toContain('dual batch one')

    ws.emitMessage(logFrame('worker.dual.addr', 'dual batch two', '2026-12-02T10:00:04Z'))
    await flushPromises()
    expect(wrapper.find('[data-testid="node-log-viewer"]').text()).toContain('dual batch two')
  })

  it('never reuses another node\'s merged projection when switching between equal-sized buckets', async () => {
    const nodes = [
      {
        address: 'worker.a',
        canonical_address: 'worker.a',
        kind: 'worker',
        status: 'RUNNING',
        current_epoch: 1
      },
      {
        address: 'worker.b',
        canonical_address: 'worker.b',
        kind: 'worker',
        status: 'RUNNING',
        current_epoch: 1
      }
    ]

    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.includes('/logs')) {
        return { ok: true, status: 200, text: async () => '' } as Response
      }
      const nodeMatch = url.match(/\/nodes\/([^/?]+)(\?|$)/)
      if (nodeMatch && url.startsWith('/api/v1/runs/run-switch/nodes/')) {
        const addr = decodeURIComponent(nodeMatch[1]!)
        const node = nodes.find((n) => n.canonical_address === addr || n.address === addr)!
        return jsonResponse({
          run_id: 'run-switch',
          node_addr: addr,
          current_epoch: 1,
          status: 'RUNNING',
          manual_paused: false,
          summary: node,
          conversation: [],
          decision_cards: [],
          pending_unreplied_human_count: 0,
          artifacts: []
        })
      }
      if (url.startsWith('/api/v1/runs/run-switch')) {
        return jsonResponse({
          run_id: 'run-switch',
          namespace: 'default',
          status: 'RUNNING',
          manual_paused: false,
          created_at: '2026-12-02T09:59:00Z',
          updated_at: '2026-12-02T10:00:00Z',
          nodes
        })
      }
      return jsonResponse({})
    }) as unknown as typeof fetch

    const wrapper = mount(RunDetailView, { props: { runId: 'run-switch' } })
    await flushPromises()

    const ws = MockWebSocket.instances[0]
    ws.emitOpen()

    // Both nodes accumulate exactly one live record and neither has archived history, so a cache
    // keyed on lengths and the batch counter would collide. No frame is delivered while switching.
    ws.emitMessage(logFrame('worker.a', 'only for worker a', '2026-12-02T10:00:01Z'))
    await flushPromises()
    ws.emitMessage(logFrame('worker.b', 'only for worker b', '2026-12-02T10:00:02Z'))
    await flushPromises()

    await wrapper.find('[data-node-addr="worker.a"]').trigger('click')
    await flushPromises()
    let viewer = wrapper.find('[data-testid="node-log-viewer"]').text()
    expect(viewer).toContain('only for worker a')
    expect(viewer).not.toContain('only for worker b')

    await wrapper.find('[data-node-addr="worker.b"]').trigger('click')
    await flushPromises()
    viewer = wrapper.find('[data-testid="node-log-viewer"]').text()
    expect(viewer).toContain('only for worker b')
    expect(viewer).not.toContain('only for worker a')

    // Switching back without any new frame must still show the right node.
    await wrapper.find('[data-node-addr="worker.a"]').trigger('click')
    await flushPromises()
    viewer = wrapper.find('[data-testid="node-log-viewer"]').text()
    expect(viewer).toContain('only for worker a')
    expect(viewer).not.toContain('only for worker b')
  })
})
