import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import RunDetailView from '../views/RunDetailView.vue'
import App from '../App.vue'
import { navigateTo } from '../router'
import { ApiError, connectWS, getPendingDecisionCount, setApiToken } from '../api/client'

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

describe('RunDetailView live WebSocket DAG & incremental log stream', () => {
  const originalFetch = globalThis.fetch
  const originalWS = globalThis.WebSocket

  beforeEach(() => {
    MockWebSocket.instances = []
    window.sessionStorage.clear()
    window.localStorage.clear()
    globalThis.WebSocket = MockWebSocket as unknown as typeof WebSocket
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
    globalThis.WebSocket = originalWS
    vi.restoreAllMocks()
  })

  it('connects WS with sofa.v1 + sofa.bearer.<base64url>, updates node status/epoch, and appends live sofa-events logs', async () => {
    setApiToken('my-secret-token')

    const fetchMock = vi.fn(async (input: RequestInfo | URL, _init?: RequestInit) => {
      const url = String(input)
      if (url.startsWith('/api/v1/runs/run-42/nodes/worker.plan/logs')) {
        return {
          ok: true,
          status: 200,
          text: async () =>
            JSON.stringify({
              timestamp: '2026-11-27T10:00:00Z',
              run_id: 'run-42',
              node_addr: 'worker.plan',
              epoch: 1,
              process_id: 'proc-1',
              kind: 'assistant_text',
              text: 'historical log line'
            }) + '\n'
        } as Response
      }
      if (url === '/api/v1/runs/run-42/nodes/worker.plan') {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            run_id: 'run-42',
            node_addr: 'worker.plan',
            current_epoch: 2,
            status: 'RUNNING',
            manual_paused: false,
            summary: {
              address: 'worker.plan',
              canonical_address: 'worker.plan',
              kind: 'worker',
              status: 'RUNNING',
              current_epoch: 2,
              work_branch: 'sofa/work/run-42/worker.plan',
              commit_sha: 'abc1234'
            },
            checkpoints: [
              {
                seq: 1,
                epoch: 1,
                branch: 'sofa/ckpt/run-42/worker.plan/e1',
                initial_sha: '0000',
                final_sha: '1111',
                status: 'COMPLETE',
                diary: {
                  completed: ['planned steps'],
                  next_steps: ['implement']
                }
              }
            ],
            artifacts: []
          })
        } as Response
      }
      if (url.startsWith('/api/v1/runs/run-42')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            run_id: 'run-42',
            namespace: 'default',
            status: 'RUNNING',
            manual_paused: false,
            created_at: '2026-11-27T09:59:00Z',
            updated_at: '2026-11-27T10:00:00Z',
            nodes: [
              {
                address: 'worker.plan',
                canonical_address: 'worker.plan',
                kind: 'worker',
                status: 'RUNNING',
                current_epoch: 1
              },
              {
                address: 'merge.main',
                canonical_address: 'merge.main',
                kind: 'merge',
                status: 'PENDING',
                current_epoch: 0,
                depends_on: ['worker.plan']
              }
            ]
          })
        } as Response
      }
      return { ok: true, status: 200, json: async () => ({}) } as Response
    })
    globalThis.fetch = fetchMock as unknown as typeof fetch

    const wrapper = mount(RunDetailView, {
      props: { runId: 'run-42' }
    })

    await flushPromises()

    expect(MockWebSocket.instances.length).toBe(1)
    const ws = MockWebSocket.instances[0]
    expect(ws.url).toContain('/api/v1/ws?run_id=run-42')
    // base64url("my-secret-token") without '=' padding is "bXktc2VjcmV0LXRva2Vu"
    expect(ws.protocols).toEqual(['sofa.v1', 'sofa.bearer.bXktc2VjcmV0LXRva2Vu'])

    ws.emitOpen()
    ws.emitMessage({
      topic: 'sofa.run.events',
      type: 'node_status',
      run_id: 'run-42',
      node_addr: 'worker.plan',
      epoch: 2,
      timestamp: '2026-11-27T10:00:03Z',
      payload: {
        run_id: 'run-42',
        node_addr: 'worker.plan',
        epoch: 2,
        status: 'SUCCEEDED'
      }
    })
    await flushPromises()

    const nodeCard = wrapper.find('[data-node-addr="worker.plan"]')
    expect(nodeCard.exists()).toBe(true)
    expect(nodeCard.text()).toContain('SUCCEEDED')
    expect(nodeCard.text()).toContain('e2')

    // Open Node Inspector drawer
    await nodeCard.trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('historical log line')

    // Stream incremental sofa-events log frame
    ws.emitMessage({
      topic: 'sofa-events',
      type: 'assistant_text',
      run_id: 'run-42',
      node_addr: 'worker.plan',
      epoch: 2,
      timestamp: '2026-11-27T10:00:05Z',
      payload: {
        timestamp: '2026-11-27T10:00:05Z',
        run_id: 'run-42',
        node_addr: 'worker.plan',
        epoch: 2,
        process_id: 'proc-1',
        kind: 'assistant_text',
        text: 'live streamed line'
      }
    })
    await flushPromises()

    expect(wrapper.text()).toContain('live streamed line')

    // Send human interjection with wait_for_confirmation=true
    const textarea = wrapper.find('textarea')
    await textarea.setValue('focus on edge cases')
    const waitCheckbox = wrapper.find('[data-testid="inline-wait-for-confirmation"]')
    await waitCheckbox.setValue(true)
    await wrapper.find('form.interject-form').trigger('submit')
    await flushPromises()

    const interjectCall = fetchMock.mock.calls.find(
      ([u]) => String(u) === '/api/v1/runs/run-42/nodes/worker.plan/messages'
    )
    expect(interjectCall).toBeDefined()
    expect(JSON.parse(String(interjectCall![1]!.body))).toEqual({
      message: 'focus on edge cases',
      wait_for_confirmation: true
    })

    // Toggle Reveal Sensitive outputs
    const revealBtn = wrapper.findAll('button').find((b) => b.text().includes('Reveal Sensitive'))
    expect(revealBtn).toBeDefined()
    await revealBtn!.trigger('click')
    await flushPromises()
    expect(
      fetchMock.mock.calls.some(([u]) => String(u) === '/api/v1/runs/run-42?reveal_sensitive=true')
    ).toBe(true)
  })
})

/* ---------------------------------------------------------------------------------------------
 * Shared fixtures for the 078b workspace specs
 * ------------------------------------------------------------------------------------------- */

interface NodeSeed {
  address: string
  canonical_address?: string
  kind?: string
  status?: string
  current_epoch?: number
}

function jsonOk(body: unknown): Response {
  return {
    ok: true,
    status: 200,
    json: async () => body,
    text: async () => JSON.stringify(body)
  } as unknown as Response
}

function jsonFail(status: number, body: unknown): Response {
  return {
    ok: false,
    status,
    json: async () => body,
    text: async () => JSON.stringify(body)
  } as unknown as Response
}

function ndjsonEmpty(): Response {
  return { ok: true, status: 200, text: async () => '' } as unknown as Response
}

function logFrame(nodeAddr: string, text: string, timestamp = '2026-12-05T10:00:00Z') {
  return {
    topic: 'sofa-events',
    type: 'assistant_text',
    run_id: 'run-x',
    node_addr: nodeAddr,
    epoch: 1,
    timestamp,
    payload: {
      timestamp,
      run_id: 'run-x',
      node_addr: nodeAddr,
      epoch: 1,
      process_id: 'proc-1',
      kind: 'assistant_text',
      text
    }
  }
}

function installWorkspaceFetch(runId: string, seeds: NodeSeed[]): string[] {
  const urls: string[] = []
  const nodes = seeds.map((seed) => ({
    address: seed.address,
    canonical_address: seed.canonical_address ?? seed.address,
    kind: seed.kind ?? 'worker',
    status: seed.status ?? 'RUNNING',
    current_epoch: seed.current_epoch ?? 1
  }))
  globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input)
    urls.push(url)
    if (url.includes('/logs')) return ndjsonEmpty()
    const nodeMatch = url.match(/\/nodes\/([^/?]+)$/)
    if (nodeMatch) {
      const addr = decodeURIComponent(nodeMatch[1]!)
      const node = nodes.find((n) => n.canonical_address === addr || n.address === addr)
      return jsonOk({
        run_id: runId,
        node_addr: addr,
        current_epoch: 1,
        status: node?.status ?? 'RUNNING',
        manual_paused: false,
        summary: node,
        conversation: [],
        decision_cards: [],
        pending_unreplied_human_count: 0,
        checkpoints: [],
        artifacts: []
      })
    }
    if (url.startsWith(`/api/v1/runs/${runId}`)) {
      return jsonOk({
        run_id: runId,
        namespace: 'default',
        status: 'RUNNING',
        manual_paused: false,
        created_at: '2026-12-05T09:59:00Z',
        updated_at: '2026-12-05T10:00:00Z',
        nodes
      })
    }
    return jsonOk({})
  }) as unknown as typeof fetch
  return urls
}

describe('connectWS topic filtering and capped reconnect backoff', () => {
  const originalWS = globalThis.WebSocket

  beforeEach(() => {
    MockWebSocket.instances = []
    window.sessionStorage.clear()
    globalThis.WebSocket = MockWebSocket as unknown as typeof WebSocket
  })

  afterEach(() => {
    globalThis.WebSocket = originalWS
    vi.useRealTimers()
    vi.restoreAllMocks()
  })

  it('keeps the run-only URL byte-exact and only appends topics when asked', () => {
    const legacy = connectWS('run-42', () => {})
    expect(MockWebSocket.instances[0].url).toBe('ws://127.0.0.1:8080/api/v1/ws?run_id=run-42')
    legacy.close()

    connectWS('run-42', () => {}, { topics: [] })
    expect(MockWebSocket.instances[1].url).toBe('ws://127.0.0.1:8080/api/v1/ws?run_id=run-42')

    connectWS(undefined, () => {}, { topics: ['sofa.run.events'] })
    expect(MockWebSocket.instances[2].url).toBe(
      'ws://127.0.0.1:8080/api/v1/ws?topics=sofa.run.events'
    )

    connectWS('run-42', () => {}, { topics: ['sofa.run.events', 'sofa-events'] })
    expect(MockWebSocket.instances[3].url).toBe(
      'ws://127.0.0.1:8080/api/v1/ws?run_id=run-42&topics=sofa.run.events%2Csofa-events'
    )
  })

  it('still accepts the legacy callbacks object', () => {
    const onStatus = vi.fn()
    connectWS('run-42', { onEvent: () => {}, onStatusChange: onStatus })
    expect(MockWebSocket.instances[0].url).toBe('ws://127.0.0.1:8080/api/v1/ws?run_id=run-42')
    expect(onStatus).toHaveBeenCalledWith('connecting')
  })

  it('reconnects with 500/1000/2000/5000 ms capped backoff and never after close()', async () => {
    vi.useFakeTimers()
    const handle = connectWS(undefined, () => {}, { topics: ['sofa.run.events'] })
    expect(MockWebSocket.instances).toHaveLength(1)
    MockWebSocket.instances[0].onopen?.(new Event('open'))

    const delays = [500, 1000, 2000, 5000, 5000]
    for (const delay of delays) {
      const socket = MockWebSocket.instances[MockWebSocket.instances.length - 1]
      const before = MockWebSocket.instances.length
      socket.onclose?.(new CloseEvent('close'))
      await vi.advanceTimersByTimeAsync(delay - 1)
      expect(MockWebSocket.instances).toHaveLength(before)
      await vi.advanceTimersByTimeAsync(1)
      expect(MockWebSocket.instances).toHaveLength(before + 1)
    }

    // An explicit close is deliberate: it must never schedule another attempt.
    const last = MockWebSocket.instances[MockWebSocket.instances.length - 1]
    const lateClose = last.onclose
    const settled = MockWebSocket.instances.length
    handle.close()
    expect(last.close).toHaveBeenCalled()
    lateClose?.(new CloseEvent('close'))
    await vi.advanceTimersByTimeAsync(60000)
    expect(MockWebSocket.instances).toHaveLength(settled)
  })

  it('honours autoReconnect: false', async () => {
    vi.useFakeTimers()
    connectWS(undefined, () => {}, { topics: ['sofa.run.events'], autoReconnect: false })
    expect(MockWebSocket.instances).toHaveLength(1)
    MockWebSocket.instances[0].onclose?.(new CloseEvent('close'))
    await vi.advanceTimersByTimeAsync(10000)
    expect(MockWebSocket.instances).toHaveLength(1)
  })
})

describe('getPendingDecisionCount (badge endpoint)', () => {
  const originalFetch = globalThis.fetch

  afterEach(() => {
    globalThis.fetch = originalFetch
    vi.restoreAllMocks()
  })

  it('uses count_only=true and never downloads widget payloads', async () => {
    const urls: string[] = []
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      urls.push(String(input))
      return jsonOk({ count: 3 })
    }) as unknown as typeof fetch

    await expect(getPendingDecisionCount()).resolves.toBe(3)
    expect(urls).toEqual(['/api/v1/decisions?status=PENDING&count_only=true'])
  })

  it('counts an ignored count_only response without a second request', async () => {
    const urls: string[] = []
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      urls.push(String(input))
      return jsonOk({ decisions: [{ card_id: 'a' }, { card_id: 'b' }] })
    }) as unknown as typeof fetch

    await expect(getPendingDecisionCount()).resolves.toBe(2)
    expect(urls).toHaveLength(1)
  })

  it('falls back to exclude_widgets length counting when count_only is unsupported', async () => {
    const urls: string[] = []
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      urls.push(url)
      if (url.includes('count_only=true')) return jsonFail(500, { error: 'unsupported' })
      return jsonOk({ decisions: [{ card_id: 'a' }] })
    }) as unknown as typeof fetch

    await expect(getPendingDecisionCount()).resolves.toBe(1)
    expect(urls).toEqual([
      '/api/v1/decisions?status=PENDING&count_only=true',
      '/api/v1/decisions?status=PENDING&exclude_widgets=true'
    ])
    expect(urls.some((url) => url.includes('widget_html'))).toBe(false)
  })

  it('surfaces auth failures instead of silently falling back', async () => {
    const urls: string[] = []
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      urls.push(String(input))
      return jsonFail(401, { error: 'unauthorized' })
    }) as unknown as typeof fetch

    await expect(getPendingDecisionCount()).rejects.toBeInstanceOf(ApiError)
    expect(urls).toHaveLength(1)
  })
})

describe('RunDetailView full-bleed DAG workspace', () => {
  const originalFetch = globalThis.fetch
  const originalWS = globalThis.WebSocket

  beforeEach(() => {
    MockWebSocket.instances = []
    window.sessionStorage.clear()
    navigateTo('/runs')
    globalThis.WebSocket = MockWebSocket as unknown as typeof WebSocket
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
    globalThis.WebSocket = originalWS
    vi.restoreAllMocks()
  })

  it('streams each expanded card its own node frames without cross-talk', async () => {
    installWorkspaceFetch('run-par', [
      { address: 'worker.a', status: 'RUNNING' },
      { address: 'worker.b', status: 'RUNNING' }
    ])

    const wrapper = mount(RunDetailView, { props: { runId: 'run-par' } })
    await flushPromises()

    await wrapper
      .find('[data-node-addr="worker.a"] [data-testid="dag-node-expand-toggle"]')
      .trigger('click')
    await flushPromises()
    await wrapper
      .find('[data-node-addr="worker.b"] [data-testid="dag-node-expand-toggle"]')
      .trigger('click')
    await flushPromises()

    expect(wrapper.findAll('[data-testid="node-inline-panel"]')).toHaveLength(2)

    const ws = MockWebSocket.instances[0]
    ws.emitOpen()
    ws.emitMessage(logFrame('worker.a', 'only for a'))
    await flushPromises()
    ws.emitMessage(logFrame('worker.b', 'only for b'))
    await flushPromises()

    const panelA = wrapper.find('[data-node-addr="worker.a"] [data-testid="node-log-viewer"]')
    const panelB = wrapper.find('[data-node-addr="worker.b"] [data-testid="node-log-viewer"]')
    expect(panelA.exists()).toBe(true)
    expect(panelB.exists()).toBe(true)
    expect(panelA.text()).toContain('only for a')
    expect(panelA.text()).not.toContain('only for b')
    expect(panelB.text()).toContain('only for b')
    expect(panelB.text()).not.toContain('only for a')
    wrapper.unmount()
  })

  it('focuses and expands ?node= deep links after the run payload lands', async () => {
    navigateTo('/runs/run-deep?node=merge.main')
    installWorkspaceFetch('run-deep', [
      { address: 'worker.plan', status: 'RUNNING' },
      { address: 'merge.main', kind: 'merge', status: 'PENDING', current_epoch: 0 }
    ])

    const wrapper = mount(RunDetailView, { props: { runId: 'run-deep' } })
    await flushPromises()

    const card = wrapper.find('[data-node-addr="merge.main"]')
    expect(card.exists()).toBe(true)
    expect(card.classes()).toContain('is-focused')
    expect(card.find('[data-testid="node-inline-panel"]').exists()).toBe(true)
    expect(wrapper.find('[data-node-addr="worker.plan"] [data-testid="node-inline-panel"]').exists()).toBe(
      false
    )
    wrapper.unmount()
  })

  it('rotates focus through RUNNING nodes and keeps ?node= in sync', async () => {
    navigateTo('/runs/run-rot')
    installWorkspaceFetch('run-rot', [
      { address: 'worker.a', status: 'RUNNING' },
      { address: 'worker.b', status: 'RUNNING' },
      { address: 'merge.main', kind: 'merge', status: 'PENDING', current_epoch: 0 }
    ])

    const wrapper = mount(RunDetailView, { props: { runId: 'run-rot' } })
    await flushPromises()

    const rotate = wrapper.find('[data-testid="rotate-running-beacon"]')
    expect(rotate.exists()).toBe(true)

    await rotate.trigger('click')
    await flushPromises()
    expect(new URLSearchParams(window.location.search).get('node')).toBe('worker.a')
    expect(wrapper.find('[data-node-addr="worker.a"]').classes()).toContain('is-focused')

    await rotate.trigger('click')
    await flushPromises()
    expect(new URLSearchParams(window.location.search).get('node')).toBe('worker.b')
    expect(wrapper.find('[data-node-addr="worker.b"]').classes()).toContain('is-focused')

    await rotate.trigger('click')
    await flushPromises()
    expect(new URLSearchParams(window.location.search).get('node')).toBe('worker.a')
    wrapper.unmount()
  })

  it('opens a bottom sheet instead of expanding a card on narrow viewports', async () => {
    const originalMatchMedia = window.matchMedia
    Object.defineProperty(window, 'matchMedia', {
      configurable: true,
      value: (query: string) => ({
        matches: query.includes('max-width: 767px'),
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false
      })
    })

    try {
      navigateTo('/runs/run-mobile')
      installWorkspaceFetch('run-mobile', [
        { address: 'worker.a', status: 'RUNNING' },
        { address: 'worker.b', status: 'RUNNING' }
      ])

      const wrapper = mount(RunDetailView, { props: { runId: 'run-mobile' } })
      await flushPromises()

      await wrapper.find('[data-node-addr="worker.a"]').trigger('click')
      await flushPromises()

      const sheet = document.body.querySelector('[data-testid="mobile-node-sheet"]') as HTMLElement | null
      expect(sheet).not.toBeNull()
      expect(sheet!.querySelector('[data-testid="node-inline-panel"]')).not.toBeNull()
      expect(sheet!.style.height).toBe('78dvh')
      expect(wrapper.find('[data-node-addr="worker.a"] [data-testid="node-inline-panel"]').exists()).toBe(
        false
      )
      expect(wrapper.find('[data-testid="node-inspector-drawer"]').exists()).toBe(false)

      const handle = document.body.querySelector('[data-testid="mobile-sheet-handle"]') as HTMLElement
      handle.click()
      await flushPromises()
      expect(
        (document.body.querySelector('[data-testid="mobile-node-sheet"]') as HTMLElement).style.height
      ).toBe('94dvh')

      const close = document.body.querySelector('[data-testid="mobile-sheet-close"]') as HTMLElement
      close.click()
      await flushPromises()
      expect(document.body.querySelector('[data-testid="mobile-node-sheet"]')).toBeNull()
      wrapper.unmount()
    } finally {
      Object.defineProperty(window, 'matchMedia', { configurable: true, value: originalMatchMedia })
    }
  })
})

describe('App shell — global topic filter, coalesced badge and reconnect', () => {
  const originalFetch = globalThis.fetch
  const originalWS = globalThis.WebSocket

  beforeEach(() => {
    MockWebSocket.instances = []
    window.sessionStorage.clear()
    window.history.replaceState({}, '', '/settings')
    navigateTo('/settings')
    globalThis.WebSocket = MockWebSocket as unknown as typeof WebSocket
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
    globalThis.WebSocket = originalWS
    vi.restoreAllMocks()
  })

  function installShellFetch(): string[] {
    const decisionUrls: string[] = []
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.startsWith('/api/v1/decisions')) {
        decisionUrls.push(url)
        return jsonOk({ count: 0 })
      }
      if (url.startsWith('/api/v1/envs')) return jsonOk({ envs: [] })
      if (url.startsWith('/api/v1/secrets')) return jsonOk({ secrets: [] })
      if (url.startsWith('/api/v1/runs')) return jsonOk({ runs: [] })
      return jsonOk({})
    }) as unknown as typeof fetch
    return decisionUrls
  }

  it('subscribes the global socket to run and system events', async () => {
    const decisionUrls = installShellFetch()
    const wrapper = mount(App)
    await flushPromises()

    const globalSocket = MockWebSocket.instances[0]
    expect(globalSocket.url).toBe('ws://127.0.0.1:8080/api/v1/ws?topics=sofa.run.events%2Csofa.system.events')
    expect(globalSocket.url).not.toContain('run_id=')
    expect(decisionUrls).toEqual(['/api/v1/decisions?status=PENDING&count_only=true'])
    wrapper.unmount()
  })

  it('coalesces a burst of ten run events into one pending-count refresh', async () => {
    const decisionUrls = installShellFetch()
    const wrapper = mount(App)
    await flushPromises()

    const baseline = decisionUrls.length
    expect(baseline).toBe(1)

    const globalSocket = MockWebSocket.instances[0]
    for (let i = 0; i < 10; i++) {
      globalSocket.emitMessage({
        topic: 'sofa.run.events',
        type: 'run.status',
        run_id: 'run-1',
        timestamp: '2026-12-05T10:00:00Z',
        payload: { status: 'WAITING_HUMAN' }
      })
    }
    await flushPromises()
    expect(decisionUrls.length).toBe(baseline + 1)

    // After the 300 ms window closes a new burst is allowed to refresh again.
    await new Promise((resolve) => setTimeout(resolve, 340))
    globalSocket.emitMessage({
      topic: 'sofa.run.events',
      type: 'run.status',
      run_id: 'run-1',
      timestamp: '2026-12-05T10:00:01Z',
      payload: { status: 'WAITING_HUMAN' }
    })
    await flushPromises()
    expect(decisionUrls.length).toBe(baseline + 2)
    wrapper.unmount()
  })

  it('reconnects the global feed after an unintentional close', async () => {
    installShellFetch()
    const wrapper = mount(App)
    await flushPromises()

    const before = MockWebSocket.instances.length
    MockWebSocket.instances[0].onclose?.(new CloseEvent('close'))
    await new Promise((resolve) => setTimeout(resolve, 700))
    await flushPromises()

    expect(MockWebSocket.instances.length).toBe(before + 1)
    expect(MockWebSocket.instances[MockWebSocket.instances.length - 1].url).toContain(
      'topics=sofa.run.events%2Csofa.system.events'
    )
    wrapper.unmount()
  })
})
