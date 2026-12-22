import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises, type VueWrapper } from '@vue/test-utils'
import App from '../App.vue'
import RunDetailView from '../views/RunDetailView.vue'
import NodeInspectorDrawer from '../components/NodeInspectorDrawer.vue'
import DecisionCardItem from '../components/DecisionCardItem.vue'
import ArtifactTextPreview from '../components/ArtifactTextPreview.vue'
import { navigateTo } from '../router'
import type { DecisionCard, PublishedArtifact } from '../api/types'

/**
 * Contract-level tests for slice 008 remediation (QC-001..QC-007). These specs
 * deliberately do NOT mock `../api/client`; the real client runs and every
 * assertion happens at the HTTP boundary (`globalThis.fetch`) so endpoint,
 * verb, header and JSON payload parity are provable.
 */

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

  emitMessage(data: unknown) {
    this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(data) }))
  }
}

function json(body: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
    text: async () => JSON.stringify(body)
  } as unknown as Response
}

function rawText(body: string, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => JSON.parse(body),
    text: async () => body
  } as unknown as Response
}

interface Inflight {
  url: string
  method: string
  body: unknown
  headers: Headers
  resolve: (resp: Response) => void
  reject: (err: unknown) => void
}

let inflight: Inflight[] = []

// Wrappers stay reactive after a test ends, so unmount them before the next
// test resets the router and the global WebSocket mock.
const mountedWrappers: Array<{ unmount: () => void }> = []

// eslint-disable-next-line @typescript-eslint/no-explicit-any
function mountTracked(component: unknown, options?: unknown): VueWrapper<any> {
  const wrapper = mount(component as never, options as never) as unknown as VueWrapper<any>
  mountedWrappers.push(wrapper)
  return wrapper
}

function installDeferredFetch() {
  const mock = vi.fn(
    (input: RequestInfo | URL, init?: RequestInit) =>
      new Promise<Response>((resolve, reject) => {
        inflight.push({
          url: String(input),
          method: init?.method ?? 'GET',
          body: init?.body,
          headers: new Headers(init?.headers ?? {}),
          resolve,
          reject
        })
      })
  )
  globalThis.fetch = mock as unknown as typeof fetch
  return mock
}

function installFetch(router: (url: string, init?: RequestInit) => Response) {
  const mock = vi.fn((input: RequestInfo | URL, init?: RequestInit) =>
    Promise.resolve(router(String(input), init))
  )
  globalThis.fetch = mock as unknown as typeof fetch
  return mock
}

function take(match: string, ordinal = 0): Inflight {
  const matches = inflight.filter((r) => r.url.includes(match))
  const target = matches[ordinal]
  if (!target) {
    throw new Error(`no in-flight request #${ordinal} matching ${match}: [${inflight.map((r) => r.url).join(', ')}]`)
  }
  inflight.splice(inflight.indexOf(target), 1)
  return target
}

function artifact(overrides: Partial<PublishedArtifact> = {}): PublishedArtifact {
  return {
    id: 'art-1',
    name: 'summary.md',
    type: 'text',
    rel_path: 'docs/summary.md',
    container_path: '/workspace/docs/summary.md',
    blob_key: 'blobs/art-1',
    sha256: 'sha-1',
    size_bytes: 32,
    ...overrides
  }
}

function card(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return {
    card_id: 'dec-1',
    run_id: 'run-1',
    node_addr: 'worker.a',
    epoch: 1,
    kind: 'trap_human',
    status: 'PENDING',
    question: 'Approve the generated artifacts?',
    trap_type: 'human',
    trap_name: 'signoff',
    trap_options: [
      { id: 'approve', label: 'Approve' },
      { id: 'rework', label: 'Rework', require_feedback: true }
    ],
    created_at: '2026-11-27T10:00:00Z',
    updated_at: '2026-11-27T10:00:00Z',
    ...overrides
  }
}

function nodeDetail(nodeAddr: string, extra: Record<string, unknown> = {}) {
  return {
    run_id: 'run-1',
    node_addr: nodeAddr,
    current_epoch: 1,
    status: 'WAITING_HUMAN',
    manual_paused: false,
    artifacts: [],
    ...extra
  }
}

function runDetail(nodes: Array<Record<string, unknown>> = []) {
  return {
    run_id: 'run-1',
    namespace: 'default',
    status: 'WAITING_HUMAN',
    manual_paused: false,
    created_at: '2026-11-27T10:00:00Z',
    updated_at: '2026-11-27T10:00:00Z',
    nodes
  }
}

function runNode(overrides: Record<string, unknown> = {}) {
  return {
    address: 'worker.a',
    canonical_address: 'worker.a',
    kind: 'worker',
    status: 'WAITING_HUMAN',
    current_epoch: 1,
    ...overrides
  }
}

function decisionConversation() {
  return [
    {
      id: 'conv-dec-1',
      timeline_seq: 1,
      kind: 'decision_request',
      card_id: 'dec-1',
      question: 'Approve the generated artifacts?',
      epoch: 1,
      created_at: '2026-11-27T10:00:00Z'
    }
  ]
}

describe('pending WAITING_HUMAN contract (real client, HTTP-boundary)', () => {
  const originalFetch = globalThis.fetch
  const originalWS = globalThis.WebSocket

  beforeEach(() => {
    inflight = []
    MockWebSocket.instances = []
    window.sessionStorage.clear()
    window.localStorage.clear()
    window.history.replaceState({}, '', '/')
    navigateTo('/')
    globalThis.WebSocket = MockWebSocket as unknown as typeof WebSocket
  })

  afterEach(() => {
    mountedWrappers.splice(0).forEach((wrapper) => {
      try {
        wrapper.unmount()
      } catch {
        // ignore double-unmount
      }
    })
    globalThis.fetch = originalFetch
    globalThis.WebSocket = originalWS
    vi.restoreAllMocks()
  })

  it('QC-001: never exposes or submits the previous node approval after the selection changes', async () => {
    installDeferredFetch()
    const wrapper = mountTracked(NodeInspectorDrawer, {
      props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
    })
    await flushPromises()

    expect(inflight.map((r) => r.url)).toEqual([
      '/api/v1/runs/run-1/nodes/worker.a',
      '/api/v1/runs/run-1/nodes/worker.a/logs?tail_lines=500'
    ])

    // Operator selects node B while node A is still loading.
    await wrapper.setProps({ nodeAddr: 'worker.b' })
    await flushPromises()

    take('/nodes/worker.b/logs').resolve(rawText(''))
    take('/nodes/worker.b').resolve(
      json(nodeDetail('worker.b', { summary: { address: 'worker.b', canonical_address: 'worker.b' } }))
    )
    await flushPromises()

    take('/api/v1/decisions').resolve(json({ decisions: [card({ card_id: 'dec-b', node_addr: 'worker.b' })] }))
    await flushPromises()

    expect(wrapper.findAll('[data-decision-id]')).toHaveLength(1)
    expect(wrapper.find('[data-decision-id="dec-b"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="trap-option-dec-a-approve"]').exists()).toBe(false)

    // Late responses for the abandoned selection must be discarded entirely.
    take('/nodes/worker.a/logs').resolve(rawText(''))
    take('/nodes/worker.a').resolve(
      json(
        nodeDetail('worker.a', {
          summary: { address: 'worker.a', canonical_address: 'worker.a' },
          artifacts: [artifact()]
        })
      )
    )
    await flushPromises()

    // No decision list request was issued for the stale selection.
    expect(inflight.filter((r) => r.url.startsWith('/api/v1/decisions'))).toHaveLength(0)
    expect(wrapper.find('[data-decision-id="dec-a"]').exists()).toBe(false)
    expect(wrapper.find('[data-decision-id="dec-b"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('worker.b')
  })

  it('QC-001/QC-007: an old-node decision response that lands after the switch is discarded', async () => {
    // Node A is fully loaded first, so its listDecisions request really is
    // issued; the response is then withheld until node B is on screen. This is
    // what exercises the listDecisions success-generation guard.
    installDeferredFetch()
    const wrapper = mountTracked(NodeInspectorDrawer, {
      props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
    })
    await flushPromises()

    take('/nodes/worker.a/logs').resolve(rawText(''))
    take('/nodes/worker.a').resolve(
      json(nodeDetail('worker.a', { summary: { address: 'worker.a', canonical_address: 'worker.a' } }))
    )
    await flushPromises()

    const staleDecisionRequest = take('/api/v1/decisions')
    expect(staleDecisionRequest.url).toContain('run_id=run-1')
    expect(staleDecisionRequest.url).toContain('status=PENDING')

    await wrapper.setProps({ nodeAddr: 'worker.b' })
    await flushPromises()

    take('/nodes/worker.b/logs').resolve(rawText(''))
    take('/nodes/worker.b').resolve(
      json(nodeDetail('worker.b', { summary: { address: 'worker.b', canonical_address: 'worker.b' } }))
    )
    await flushPromises()

    take('/api/v1/decisions').resolve(
      json({ decisions: [card({ card_id: 'dec-b', node_addr: 'worker.b' })] })
    )
    await flushPromises()

    expect(wrapper.find('[data-decision-id="dec-b"]').exists()).toBe(true)

    // Now the decisions request issued for node A finally answers.
    staleDecisionRequest.resolve(
      json({ decisions: [card({ card_id: 'dec-a', node_addr: 'worker.a' })] })
    )
    await flushPromises()

    expect(wrapper.find('[data-decision-id="dec-a"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="trap-option-dec-a-approve"]').exists()).toBe(false)
    expect(wrapper.findAll('[data-decision-id]')).toHaveLength(1)
    expect(wrapper.find('[data-decision-id="dec-b"]').exists()).toBe(true)
  })

  it('QC-011: a failed load for the newly selected node never keeps the previous pending artifacts', async () => {
    installDeferredFetch()
    const wrapper = mountTracked(NodeInspectorDrawer, {
      props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
    })
    await flushPromises()

    take('/nodes/worker.a/logs').resolve(rawText(''))
    take('/nodes/worker.a').resolve(
      json(
        nodeDetail('worker.a', {
          summary: { address: 'worker.a', canonical_address: 'worker.a' },
          artifacts: [artifact({ id: 'art-a', name: 'a.md', rel_path: 'docs/a.md' })]
        })
      )
    )
    await flushPromises()

    take('/api/v1/decisions').resolve(json({ decisions: [] }))
    await flushPromises()

    expect(wrapper.text()).toContain('docs/a.md')

    await wrapper.setProps({ nodeAddr: 'worker.b' })
    await flushPromises()

    take('/nodes/worker.b/logs').resolve(rawText(''))
    take('/nodes/worker.b').reject(new Error('node b unavailable'))
    await flushPromises()

    // The new selection failed, but node A's review state must be gone.
    expect(wrapper.text()).not.toContain('docs/a.md')
    expect(wrapper.text()).not.toContain('a.md')
    expect(wrapper.text()).toContain('node b unavailable')
  })

  it('QC-011: a successful load for the newly selected node never keeps the previous prepared links', async () => {
    installDeferredFetch()
    const wrapper = mountTracked(NodeInspectorDrawer, {
      props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
    })
    await flushPromises()

    take('/nodes/worker.a/logs').resolve(rawText(''))
    take('/nodes/worker.a').resolve(
      json(
        nodeDetail('worker.a', {
          summary: { address: 'worker.a', canonical_address: 'worker.a' },
          artifacts: [artifact({ id: 'bin-a', name: 'bundle.tar', rel_path: 'out/bundle.tar', type: 'binary' })]
        })
      )
    )
    await flushPromises()

    take('/api/v1/decisions').resolve(json({ decisions: [] }))
    await flushPromises()

    // Operator prepares ticketed links for node A's binary artifact.
    const downloadButton = wrapper.findAll('button').find((btn) => btn.text() === 'Open / Download')
    expect(downloadButton).toBeTruthy()
    await downloadButton!.trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="prepare-artifact-links"]').exists()).toBe(true)

    await wrapper.setProps({ nodeAddr: 'worker.b' })
    await flushPromises()

    take('/nodes/worker.b/logs').resolve(rawText(''))
    take('/nodes/worker.b').resolve(
      json(
        nodeDetail('worker.b', {
          summary: { address: 'worker.b', canonical_address: 'worker.b' },
          artifacts: []
        })
      )
    )
    await flushPromises()

    take('/api/v1/decisions').resolve(json({ decisions: [] }))
    await flushPromises()

    // B loaded successfully but has no artifacts of its own.
    expect(wrapper.find('[data-testid="prepare-artifact-links"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="artifact-link-actions"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('bundle.tar')
    expect(wrapper.text()).toContain('worker.b')
  })

  it('QC-001/QC-007: submits the selected trap option, reloads the inspector, and never navigates', async () => {
    const pathBefore = window.location.pathname
    let nodeGets = 0
    const fetchMock = installFetch((url, init) => {
      const method = init?.method ?? 'GET'
      if (url === '/api/v1/runs/run-1/nodes/worker.a' && method === 'GET') {
        nodeGets += 1
        return json(nodeDetail('worker.a', { summary: { address: 'worker.a', canonical_address: 'worker.a' } }))
      }
      if (url.includes('/nodes/worker.a/logs')) return rawText('')
      if (url.startsWith('/api/v1/decisions?')) return json({ decisions: [card()] })
      if (url === '/api/v1/decisions/dec-1/respond' && method === 'POST') return json({})
      throw new Error(`unexpected request ${method} ${url}`)
    })

    const wrapper = mountTracked(NodeInspectorDrawer, {
      props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
    })
    await flushPromises()

    const approve = wrapper.find('[data-testid="trap-option-dec-1-approve"]')
    expect(approve.exists()).toBe(true)
    await wrapper.find('[data-testid="submit-decision-dec-1"]').trigger('click')
    await flushPromises()

    const respondCall = fetchMock.mock.calls.find(
      (call) => String(call[0]) === '/api/v1/decisions/dec-1/respond'
    )
    expect(respondCall).toBeTruthy()
    const respondInit = respondCall?.[1] as RequestInit | undefined
    expect(respondInit?.method).toBe('POST')
    expect(JSON.parse(String(respondInit?.body))).toEqual({
      run_id: 'run-1',
      node_addr: 'worker.a',
      selected_option: 'approve',
      answer_text: ''
    })
    // Inspector reloaded from the server after the decision.
    expect(nodeGets).toBe(2)
    // Inline approval never navigates away from /runs/<run_id>.
    expect(window.location.pathname).toBe(pathBefore)
  })

  it('QC-007: a gated trap option requires feedback and submits only the trap payload inline', async () => {
    const fetchMock = installFetch((url, init) => {
      const method = init?.method ?? 'GET'
      if (url === '/api/v1/runs/run-1/nodes/worker.a' && method === 'GET') {
        return json(nodeDetail('worker.a', { summary: { address: 'worker.a', canonical_address: 'worker.a' } }))
      }
      if (url.includes('/nodes/worker.a/logs')) return rawText('')
      if (url.startsWith('/api/v1/decisions?')) return json({ decisions: [card()] })
      if (url.startsWith('/api/v1/decisions/dec-1/respond')) return json({})
      throw new Error(`unexpected request ${method} ${url}`)
    })

    const wrapper = mountTracked(NodeInspectorDrawer, {
      props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
    })
    await flushPromises()

    await wrapper.find('[data-testid="trap-option-dec-1-rework"]').setValue()
    const submit = wrapper.find('[data-testid="submit-decision-dec-1"]')
    expect(submit.attributes('disabled')).toBeDefined()

    await wrapper.find('[data-testid="feedback-dec-1"]').setValue('needs another pass')
    expect(submit.attributes('disabled')).toBeUndefined()
    await submit.trigger('click')
    await flushPromises()

    const respondCall = fetchMock.mock.calls.find((call) =>
      String(call[0]).startsWith('/api/v1/decisions/dec-1/respond')
    )
    const respondInit = respondCall?.[1] as RequestInit | undefined
    expect(JSON.parse(String(respondInit?.body))).toEqual({
      run_id: 'run-1',
      node_addr: 'worker.a',
      selected_option: 'rework',
      answer_text: 'needs another pass'
    })
  })

  it('QC-002: discards an out-of-order artifact response from the previous artifact identity', async () => {
    installDeferredFetch()
    const wrapper = mountTracked(ArtifactTextPreview, {
      props: { runId: 'run-1', artifactId: 'art-a', title: 'a.md' }
    })
    await flushPromises()

    expect(inflight.map((r) => r.url)).toEqual(['/api/v1/runs/run-1/artifacts/art-a/preview-ticket'])
    take('artifacts/art-a/preview-ticket').resolve(json({ ticket: 'tkt-a' }))
    await flushPromises()

    // Content for artifact A is in flight when the operator switches to B.
    const contentA = take('artifacts/art-a/content')
    await wrapper.setProps({ artifactId: 'art-b', title: 'b.md' })
    await flushPromises()

    expect(wrapper.find('[data-testid="artifact-download"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="artifact-open"]').exists()).toBe(false)

    contentA.resolve(rawText('<script>alert("artifact-a")</script>'))
    await flushPromises()
    expect(wrapper.find('pre').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('artifact-a')

    take('artifacts/art-b/preview-ticket').resolve(json({ ticket: 'tkt-b' }))
    await flushPromises()
    const contentB = take('artifacts/art-b/content')
    contentB.resolve(rawText('BODY-B'))
    await flushPromises()

    expect(wrapper.find('pre').text()).toBe('BODY-B')
    expect(wrapper.find('[data-testid="artifact-download"]').attributes('href')).toContain('tkt-b')
    expect(wrapper.find('[data-testid="artifact-open"]').attributes('href')).toContain('tkt-b')
    expect(wrapper.find('[data-testid="artifact-open"]').attributes('target')).toBe('_blank')
  })

  it('QC-002: clears previously minted links when the new artifact ticket cannot be minted', async () => {
    let ticketForB = 'fail'
    installFetch((url) => {
      if (url.includes('artifacts/art-a/preview-ticket')) return json({ ticket: 'tkt-a' })
      if (url.includes('artifacts/art-a/content')) return rawText('A')
      if (url.includes('artifacts/art-b/preview-ticket')) {
        return ticketForB === 'fail' ? json({ error: 'ticket denied' }, 403) : json({ ticket: 'tkt-b' })
      }
      throw new Error(`unexpected ${url}`)
    })

    const wrapper = mountTracked(ArtifactTextPreview, {
      props: { runId: 'run-1', artifactId: 'art-a', title: 'a.md' }
    })
    await flushPromises()
    expect(wrapper.find('[data-testid="artifact-download"]').exists()).toBe(true)

    await wrapper.setProps({ artifactId: 'art-b', title: 'b.md' })
    await flushPromises()

    expect(wrapper.find('[data-testid="artifact-download"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="artifact-open"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('ticket denied')
    expect(wrapper.find('pre').exists()).toBe(false)

    ticketForB = 'ok'
    await wrapper.find('button').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="artifact-download"]').attributes('href')).toContain('tkt-b')
  })

  it('QC-002: keeps the current artifact ticketed link when only its text fetch fails', async () => {
    installFetch((url) => {
      if (url.includes('preview-ticket')) return json({ ticket: 'tkt-a' })
      return json({ error: 'content exploded' }, 500)
    })

    const wrapper = mountTracked(ArtifactTextPreview, {
      props: { runId: 'run-1', artifactId: 'art-a', title: 'a.md' }
    })
    await flushPromises()

    expect(wrapper.text()).toContain('content exploded')
    expect(wrapper.find('pre').exists()).toBe(false)
    expect(wrapper.find('[data-testid="artifact-download"]').attributes('href')).toContain('tkt-a')
    expect(wrapper.find('[data-testid="artifact-open"]').attributes('href')).toContain('tkt-a')
  })

  it('QC-003: caps the displayed preview at 200 KiB of UTF-8 bytes without splitting characters', async () => {
    const multibyte = 'é'.repeat(120_000) // 240,000 UTF-8 bytes
    expect(new TextEncoder().encode(multibyte).length).toBe(240_000)
    installFetch((url) =>
      url.includes('preview-ticket') ? json({ ticket: 'tkt-1' }) : rawText(multibyte)
    )

    const wrapper = mountTracked(ArtifactTextPreview, {
      props: { runId: 'run-1', artifactId: 'art-1', title: 'notes.txt' }
    })
    await flushPromises()

    const shown = wrapper.find('pre').text()
    expect(new TextEncoder().encode(shown).length).toBe(200 * 1024)
    expect(shown).not.toContain('\uFFFD')
    expect(shown.endsWith('é')).toBe(true)
    expect(wrapper.find('[data-testid="artifact-truncated"]').exists()).toBe(true)
  })

  it('QC-003: applies the cap to the pretty-printed JSON, not the raw payload', async () => {
    const compact = JSON.stringify({
      items: Array.from({ length: 12_500 }, (_, i) => `value-${i}`)
    })
    const pretty = JSON.stringify(JSON.parse(compact), null, 2)
    expect(compact.length).toBeLessThan(200 * 1024)
    expect(pretty.length).toBeGreaterThan(200 * 1024)

    installFetch((url) =>
      url.includes('preview-ticket') ? json({ ticket: 'tkt-json' }) : rawText(compact)
    )

    const wrapper = mountTracked(ArtifactTextPreview, {
      props: { runId: 'run-1', artifactId: 'art-json', title: 'data.json' }
    })
    await flushPromises()

    const shown = wrapper.find('pre').text()
    expect(new TextEncoder().encode(shown).length).toBe(200 * 1024)
    expect(shown).toContain('"items": [')
    expect(wrapper.find('[data-testid="artifact-truncated"]').exists()).toBe(true)
  })

  it('QC-003: does not truncate exactly at the boundary and truncates one byte over it', async () => {
    const exact = 'a'.repeat(200 * 1024)
    installFetch((url) =>
      url.includes('preview-ticket') ? json({ ticket: 'tkt-exact' }) : rawText(exact)
    )
    const exactWrapper = mountTracked(ArtifactTextPreview, {
      props: { runId: 'run-1', artifactId: 'art-exact', title: 'exact.txt' }
    })
    await flushPromises()
    expect(exactWrapper.find('pre').text().length).toBe(200 * 1024)
    expect(exactWrapper.find('[data-testid="artifact-truncated"]').exists()).toBe(false)
    exactWrapper.unmount()

    installFetch((url) =>
      url.includes('preview-ticket')
        ? json({ ticket: 'tkt-over' })
        : rawText('a'.repeat(200 * 1024 + 1))
    )
    const overWrapper = mountTracked(ArtifactTextPreview, {
      props: { runId: 'run-1', artifactId: 'art-over', title: 'over.txt' }
    })
    await flushPromises()
    expect(overWrapper.find('pre').text().length).toBe(200 * 1024)
    expect(overWrapper.find('[data-testid="artifact-truncated"]').exists()).toBe(true)
  })

  it('QC-007: HTML artifacts stay on the sandbox preview with the exact red-line attributes', async () => {
    const html = artifact({ id: 'art-html-1', name: 'prototype.html', rel_path: 'prototype.html', type: 'html' })
    installFetch((url, init) => {
      const method = init?.method ?? 'GET'
      if (url === '/api/v1/runs/run-1/nodes/worker.a' && method === 'GET') {
        return json(
          nodeDetail('worker.a', {
            summary: { address: 'worker.a', canonical_address: 'worker.a' },
            artifacts: [html]
          })
        )
      }
      if (url.includes('/nodes/worker.a/logs')) return rawText('')
      if (url.startsWith('/api/v1/decisions?')) return json({ decisions: [] })
      if (url.includes('artifacts/art-html-1/preview-ticket')) return json({ ticket: 'tkt-html' })
      throw new Error(`unexpected request ${method} ${url}`)
    })

    const wrapper = mountTracked(NodeInspectorDrawer, {
      props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
    })
    await flushPromises()

    const previewBtn = wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('Preview Sandbox HTML'))
    expect(previewBtn).toBeTruthy()
    await previewBtn!.trigger('click')
    await flushPromises()

    const iframe = wrapper.find('iframe')
    expect(iframe.exists()).toBe(true)
    expect(iframe.attributes('sandbox')).toBe('allow-scripts')
    expect(iframe.attributes('referrerpolicy')).toBe('no-referrer')
    expect(wrapper.html()).not.toContain('allow-same-origin')
    // No untrusted markup was injected: the artifact body never reaches v-html.
    expect(wrapper.find('pre').exists()).toBe(false)
  })

  it('QC-006: non-previewable artifacts expose persistent ticketed Download/Open anchors without a popup', async () => {
    const blob = artifact({ id: 'art-bin-1', name: 'bundle.zip', rel_path: 'dist/bundle.zip', type: 'binary' })
    const openSpy = vi.fn()
    vi.stubGlobal('open', openSpy)

    installFetch((url, init) => {
      const method = init?.method ?? 'GET'
      if (url === '/api/v1/runs/run-1/nodes/worker.a' && method === 'GET') {
        return json(
          nodeDetail('worker.a', {
            summary: { address: 'worker.a', canonical_address: 'worker.a' },
            artifacts: [blob]
          })
        )
      }
      if (url.includes('/nodes/worker.a/logs')) return rawText('')
      if (url.startsWith('/api/v1/decisions?')) return json({ decisions: [] })
      if (url.includes('artifacts/art-bin-1/preview-ticket')) return json({ ticket: 'tkt-bin' })
      throw new Error(`unexpected request ${method} ${url}`)
    })

    const wrapper = mountTracked(NodeInspectorDrawer, {
      props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
    })
    await flushPromises()

    const linkBtn = wrapper
      .findAll('button')
      .find((btn) => btn.text().includes('Open / Download'))
    expect(linkBtn).toBeTruthy()
    await linkBtn!.trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="prepare-artifact-links"]').exists()).toBe(true)
    await wrapper.find('[data-testid="prepare-artifact-links"]').trigger('click')
    await flushPromises()

    const download = wrapper.find('[data-testid="artifact-download"]')
    const open = wrapper.find('[data-testid="artifact-open"]')
    expect(download.attributes('href')).toBe(
      '/api/v1/runs/run-1/artifacts/art-bin-1/content?ticket=tkt-bin'
    )
    expect(download.attributes('download')).toBeDefined()
    expect(open.attributes('href')).toBe(
      '/api/v1/runs/run-1/artifacts/art-bin-1/content?ticket=tkt-bin'
    )
    expect(open.attributes('target')).toBe('_blank')
    expect(open.attributes('rel')).toBe('noopener noreferrer')
    expect(openSpy).not.toHaveBeenCalled()
  })

  it('QC-006: the decision card surface uses the same persistent links and reports mint failures', async () => {
    const blob = artifact({ id: 'art-bin-2', name: 'bundle.zip', rel_path: 'dist/bundle.zip', type: 'binary' })
    let mintFails = true
    installFetch((url) => {
      if (url.includes('artifacts/art-bin-2/preview-ticket')) {
        return mintFails ? json({ error: 'ticket denied' }, 403) : json({ ticket: 'tkt-bin-2' })
      }
      throw new Error(`unexpected ${url}`)
    })

    const wrapper = mountTracked(DecisionCardItem, {
      props: { card: card({ artifacts: [blob] }) }
    })
    await flushPromises()

    const openBtn = wrapper.findAll('button').find((btn) => btn.text().includes('Open / Download'))
    await openBtn!.trigger('click')
    await flushPromises()
    await wrapper.find('[data-testid="prepare-artifact-links"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="artifact-link-error"]').text()).toContain('ticket denied')
    expect(wrapper.find('[data-testid="artifact-download"]').exists()).toBe(false)

    mintFails = false
    await wrapper.find('[data-testid="prepare-artifact-links"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="artifact-download"]').attributes('href')).toContain('tkt-bin-2')
  })

  it('QC-004: recovers the pending badge after a token is saved, and clears it when removed', async () => {
    const fetchMock = installFetch((url, init) => {
      if (url.startsWith('/api/v1/runs')) return json({ runs: [] })
      if (url.startsWith('/api/v1/decisions')) {
        const headers = new Headers(init?.headers ?? {})
        return headers.get('Authorization')
          ? json({ decisions: [card({ card_id: 'dec-1' }), card({ card_id: 'dec-2' })] })
          : json({ error: 'unauthorized' }, 401)
      }
      return json({})
    })

    navigateTo('/settings')
    const wrapper = mountTracked(App)
    await flushPromises()

    expect(wrapper.find('[data-testid="pending-decisions-badge"]').exists()).toBe(false)
    expect(MockWebSocket.instances).toHaveLength(1)

    await wrapper.findAll('button').find((btn) => btn.text().includes('API Token'))!.trigger('click')
    await flushPromises()
    await wrapper.find('input[type="password"]').setValue('tok-abc')
    await wrapper.find('form').trigger('submit')
    await flushPromises()

    const badge = wrapper.find('[data-testid="pending-decisions-badge"]')
    expect(badge.exists()).toBe(true)
    expect(badge.text()).toBe('2')
    // The feed was re-established with the new credentials.
    expect(MockWebSocket.instances).toHaveLength(2)
    expect(MockWebSocket.instances[0].close).toHaveBeenCalled()
    const authorized = fetchMock.mock.calls.some((call) => {
      const headers = new Headers((call[1] as RequestInit | undefined)?.headers ?? {})
      return headers.get('Authorization') !== null
    })
    expect(authorized).toBe(true)

    await wrapper.findAll('button').find((btn) => btn.text().includes('API Token'))!.trigger('click')
    await flushPromises()
    await wrapper.findAll('button').find((btn) => btn.text() === 'Clear')!.trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="pending-decisions-badge"]').exists()).toBe(false)
    expect(MockWebSocket.instances).toHaveLength(3)
  })

  it('QC-005: an older pending-count response cannot overwrite a newer one', async () => {
    const fetchMock = installDeferredFetch()
    navigateTo('/settings')
    const wrapper = mountTracked(App)
    await flushPromises()

    const ws = MockWebSocket.instances[0]
    ws.emitMessage({
      topic: 'sofa.run.events',
      type: 'run.status',
      run_id: 'run-1',
      timestamp: '2026-11-27T10:00:00Z',
      payload: { status: 'SUCCEEDED' }
    })
    await flushPromises()

    const decisionRequests = inflight.filter((r) => r.url.startsWith('/api/v1/decisions'))
    expect(decisionRequests).toHaveLength(2)
    const [older, newer] = decisionRequests

    // Newer (WebSocket-triggered) response lands first with 3 cards.
    newer.resolve(json({ decisions: [card({ card_id: 'a' }), card({ card_id: 'b' }), card({ card_id: 'c' })] }))
    await flushPromises()
    expect(wrapper.find('[data-testid="pending-decisions-badge"]').text()).toBe('3')

    // Stale response arrives late and must be ignored.
    older.resolve(json({ decisions: [card({ card_id: 'a' })] }))
    await flushPromises()
    expect(wrapper.find('[data-testid="pending-decisions-badge"]').text()).toBe('3')
    expect(fetchMock).toHaveBeenCalled()
  })

  it('QC-005: a stale pending-count failure cannot reset a newer badge count', async () => {
    installDeferredFetch()
    navigateTo('/settings')
    const wrapper = mountTracked(App)
    await flushPromises()

    MockWebSocket.instances[0].emitMessage({
      topic: 'sofa.run.events',
      type: 'run.status',
      run_id: 'run-1',
      timestamp: '2026-11-27T10:00:00Z',
      payload: { status: 'WAITING_HUMAN' }
    })
    await flushPromises()

    const decisionRequests = inflight.filter((r) => r.url.startsWith('/api/v1/decisions'))
    expect(decisionRequests).toHaveLength(2)
    const [older, newer] = decisionRequests

    newer.resolve(json({ decisions: [card({ card_id: 'a' }), card({ card_id: 'b' })] }))
    await flushPromises()
    expect(wrapper.find('[data-testid="pending-decisions-badge"]').text()).toBe('2')

    older.resolve(json({ error: 'unavailable' }, 500))
    await flushPromises()
    expect(wrapper.find('[data-testid="pending-decisions-badge"]').text()).toBe('2')
  })

  it('Issue #152: coalesces a burst of run events with a trailing refresh that settles after DELETED', async () => {
    installDeferredFetch()
    navigateTo('/settings')
    const wrapper = mountTracked(App)
    await flushPromises()

    take('/api/v1/decisions').resolve(json({ decisions: [card({ card_id: 'dec-1' })] }))
    await flushPromises()
    expect(wrapper.find('[data-testid="pending-decisions-badge"]').text()).toBe('1')

    vi.useFakeTimers()
    try {
      const ws = MockWebSocket.instances[0]
      ws.emitMessage({
        topic: 'sofa.run.events',
        type: 'run.status',
        run_id: 'run-1',
        timestamp: '2026-11-27T10:00:00Z',
        payload: { kind: 'node_status', status: 'DELETING' }
      })
      await flushPromises()
      const leading = take('/api/v1/decisions')

      // The DELETED frame lands inside the leading request's 300ms throttle window.
      vi.advanceTimersByTime(50)
      ws.emitMessage({
        topic: 'sofa.run.events',
        type: 'run.status',
        run_id: 'run-1',
        timestamp: '2026-11-27T10:00:00Z',
        payload: { kind: 'node_status', status: 'DELETED' }
      })
      await flushPromises()
      expect(inflight.filter((r) => r.url.startsWith('/api/v1/decisions'))).toHaveLength(0)

      leading.resolve(json({ decisions: [card({ card_id: 'dec-1' })] }))
      await flushPromises()
      expect(wrapper.find('[data-testid="pending-decisions-badge"]').text()).toBe('1')

      // The guaranteed trailing refresh settles on the authoritative server count.
      await vi.advanceTimersByTimeAsync(300)
      await flushPromises()
      const trailing = take('/api/v1/decisions')
      trailing.resolve(json({ decisions: [] }))
      await flushPromises()
      expect(wrapper.find('[data-testid="pending-decisions-badge"]').exists()).toBe(false)
    } finally {
      vi.useRealTimers()
    }
  })

  it('Issue #152: a UI delete refreshes the pending decision badge', async () => {
    installDeferredFetch()
    navigateTo('/runs')
    const wrapper = mountTracked(App)
    await flushPromises()

    take('/api/v1/runs').resolve(
      json({
        runs: [
          {
            run_id: 'run-1',
            namespace: 'default',
            status: 'WAITING_HUMAN',
            created_at: '2026-11-27T10:00:00Z',
            updated_at: '2026-11-27T10:00:00Z'
          }
        ]
      })
    )
    take('/api/v1/decisions').resolve(json({ decisions: [card({ card_id: 'dec-1' })] }))
    await flushPromises()
    expect(wrapper.find('[data-testid="pending-decisions-badge"]').text()).toBe('1')

    const deleteButton = wrapper.findAll('button').find((btn) => btn.text() === 'Delete')
    expect(deleteButton).toBeTruthy()
    await deleteButton!.trigger('click')
    await flushPromises()

    const deleteRequest = inflight.find((r) => r.method === 'DELETE')
    expect(deleteRequest).toBeTruthy()
    deleteRequest!.resolve(json({ deleted: true, status: 'DELETED' }))
    await flushPromises()

    take('/api/v1/decisions').resolve(json({ decisions: [] }))
    await flushPromises()
    expect(wrapper.find('[data-testid="pending-decisions-badge"]').exists()).toBe(false)
  })

  it('QC-001: an async DELETING acknowledgment from RunDetailView refreshes the pending badge without a WS frame', async () => {
    let countGets = 0
    installFetch((url, init) => {
      const method = init?.method ?? 'GET'
      if (url === '/api/v1/runs/run-1' && method === 'GET') {
        return json(runDetail([]))
      }
      if (url === '/api/v1/decisions?status=PENDING&count_only=true') {
        countGets += 1
        return json({ count: countGets === 1 ? 1 : 0 })
      }
      if (url === '/api/v1/runs/run-1?no_wait=true' && method === 'DELETE') {
        return json({ deleted: false, status: 'DELETING' })
      }
      throw new Error(`unexpected request ${method} ${url}`)
    })

    navigateTo('/runs/run-1')
    const wrapper = mountTracked(App)
    // RunDetailView is a lazily loaded chunk in the shell, so wait for the workspace to paint.
    await vi.waitFor(() => {
      expect(wrapper.find('[data-testid="run-delete"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="pending-decisions-badge"]').text()).toBe('1')
    })
    expect(countGets).toBe(1)

    const deleteButton = wrapper.find('[data-testid="run-delete"]')
    expect(deleteButton.exists()).toBe(true)
    await deleteButton.trigger('click')
    await flushPromises()

    // No WebSocket frame is emitted: the normal async DELETING ack alone refreshes the badge.
    expect(countGets).toBe(2)
    expect(wrapper.find('[data-testid="pending-decisions-badge"]').exists()).toBe(false)
    // Async cleanup keeps the operator on the detail page (no completed-deletion navigation).
    expect(window.location.pathname).toBe('/runs/run-1')
  })

  it('QC-002: an accepted-without-resume answer keeps WAITING_HUMAN through the real inline wiring', async () => {
    let runGets = 0
    let answered = false
    installFetch((url, init) => {
      const method = init?.method ?? 'GET'
      if (url === '/api/v1/runs/run-1' && method === 'GET') {
        runGets += 1
        return json(runDetail([runNode()]))
      }
      if (url.startsWith('/api/v1/runs/run-1/nodes/worker.a/logs')) {
        return rawText('')
      }
      if (url.startsWith('/api/v1/runs/run-1/nodes/worker.a')) {
        return json(
          nodeDetail('worker.a', {
            status: 'WAITING_HUMAN',
            current_epoch: 1,
            summary: { address: 'worker.a', canonical_address: 'worker.a' },
            decision_cards: [
              answered ? card({ status: 'ANSWERED', selected_option: 'approve' }) : card()
            ],
            conversation: decisionConversation()
          })
        )
      }
      if (url.startsWith('/api/v1/decisions?')) {
        return json({ count: answered ? 0 : 1 })
      }
      if (url === '/api/v1/decisions/dec-1/respond' && method === 'POST') {
        answered = true
        return json({ accepted: true, auto_resumed: false, status: 'WAITING_HUMAN', epoch: 1 })
      }
      throw new Error(`unexpected request ${method} ${url}`)
    })

    const wrapper = mountTracked(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()
    expect(wrapper.find('[data-node-addr="worker.a"]').text()).toContain('WAITING_HUMAN')

    wrapper.findComponent({ name: 'DagCanvas' }).vm.$emit('toggle-expand', 'worker.a')
    await flushPromises()

    const item = wrapper.findAllComponents(DecisionCardItem)[0]
    expect(item.exists()).toBe(true)

    vi.useFakeTimers()
    try {
      item.vm.$emit('respond', 'dec-1', { selected_option: 'approve' })
      await flushPromises()

      const nodeCard = wrapper.find('[data-node-addr="worker.a"]')
      expect(nodeCard.text()).toContain('WAITING_HUMAN')
      expect(nodeCard.text()).not.toContain('QUEUED_SLOT')

      await vi.advanceTimersByTimeAsync(400)
      await flushPromises()
    } finally {
      vi.useRealTimers()
    }
    expect(runGets).toBeGreaterThanOrEqual(2)
  })

  it('QC-002: an auto-resumed answer transitions WAITING_HUMAN -> QUEUED_SLOT with the confirmed epoch', async () => {
    let runStatus = 'WAITING_HUMAN'
    let runEpoch = 1
    let answered = false
    installFetch((url, init) => {
      const method = init?.method ?? 'GET'
      if (url === '/api/v1/runs/run-1' && method === 'GET') {
        return json(runDetail([runNode({ status: runStatus, current_epoch: runEpoch })]))
      }
      if (url.startsWith('/api/v1/runs/run-1/nodes/worker.a/logs')) {
        return rawText('')
      }
      if (url.startsWith('/api/v1/runs/run-1/nodes/worker.a')) {
        return json(
          nodeDetail('worker.a', {
            status: answered ? 'QUEUED_SLOT' : 'WAITING_HUMAN',
            current_epoch: answered ? 2 : 1,
            summary: { address: 'worker.a', canonical_address: 'worker.a' },
            decision_cards: [
              answered ? card({ status: 'ANSWERED', selected_option: 'approve' }) : card()
            ],
            conversation: decisionConversation()
          })
        )
      }
      if (url.startsWith('/api/v1/decisions?')) {
        return json({ count: answered ? 0 : 1 })
      }
      if (url === '/api/v1/decisions/dec-1/respond' && method === 'POST') {
        answered = true
        runStatus = 'QUEUED_SLOT'
        runEpoch = 2
        return json({ accepted: true, auto_resumed: true, status: 'QUEUED_SLOT', epoch: 2 })
      }
      throw new Error(`unexpected request ${method} ${url}`)
    })

    const wrapper = mountTracked(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()

    wrapper.findComponent({ name: 'DagCanvas' }).vm.$emit('toggle-expand', 'worker.a')
    await flushPromises()

    const item = wrapper.findAllComponents(DecisionCardItem)[0]
    expect(item.exists()).toBe(true)

    vi.useFakeTimers()
    try {
      item.vm.$emit('respond', 'dec-1', { selected_option: 'approve' })
      await flushPromises()

      const nodeCard = wrapper.find('[data-node-addr="worker.a"]')
      expect(nodeCard.text()).toContain('QUEUED_SLOT')
      expect(nodeCard.text()).toContain('e2')

      await vi.advanceTimersByTimeAsync(400)
      await flushPromises()
    } finally {
      vi.useRealTimers()
    }
  })

  it('QC-001: a delayed answer response cannot overwrite a newer live RUNNING status', async () => {
    let answered = false
    let resolveRespond!: (resp: Response) => void
    const respondPromise = new Promise<Response>((resolve) => {
      resolveRespond = resolve
    })
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      const method = init?.method ?? 'GET'
      if (url === '/api/v1/runs/run-1' && method === 'GET') {
        return Promise.resolve(json(runDetail([runNode()])))
      }
      if (url.startsWith('/api/v1/runs/run-1/nodes/worker.a/logs')) {
        return Promise.resolve(rawText(''))
      }
      if (url.startsWith('/api/v1/runs/run-1/nodes/worker.a')) {
        return Promise.resolve(
          json(
            nodeDetail('worker.a', {
              status: answered ? 'QUEUED_SLOT' : 'WAITING_HUMAN',
              current_epoch: answered ? 2 : 1,
              summary: { address: 'worker.a', canonical_address: 'worker.a' },
              decision_cards: [
                answered ? card({ status: 'ANSWERED', selected_option: 'approve' }) : card()
              ],
              conversation: decisionConversation()
            })
          )
        )
      }
      if (url.startsWith('/api/v1/decisions?')) {
        return Promise.resolve(json({ count: answered ? 0 : 1 }))
      }
      if (url === '/api/v1/decisions/dec-1/respond' && method === 'POST') {
        return respondPromise
      }
      throw new Error(`unexpected request ${method} ${url}`)
    }) as unknown as typeof fetch

    const wrapper = mountTracked(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()
    expect(wrapper.find('[data-node-addr="worker.a"]').text()).toContain('WAITING_HUMAN')

    wrapper.findComponent({ name: 'DagCanvas' }).vm.$emit('toggle-expand', 'worker.a')
    await flushPromises()

    const item = wrapper.findAllComponents(DecisionCardItem)[0]
    expect(item.exists()).toBe(true)

    vi.useFakeTimers()
    try {
      item.vm.$emit('respond', 'dec-1', { selected_option: 'approve' })
      await flushPromises()

      // The answer POST is still pending while the WebSocket feed advances the node.
      const ws = MockWebSocket.instances[MockWebSocket.instances.length - 1]
      ws.emitMessage({
        topic: 'sofa.run.events',
        node_addr: 'worker.a',
        payload: {
          kind: 'node_status',
          node_addr: 'worker.a',
          status: 'QUEUED_SLOT',
          prior_status: 'WAITING_HUMAN',
          epoch: 2
        }
      })
      await flushPromises()
      ws.emitMessage({
        topic: 'sofa.run.events',
        node_addr: 'worker.a',
        payload: {
          kind: 'node_status',
          node_addr: 'worker.a',
          status: 'RUNNING',
          prior_status: 'QUEUED_SLOT',
          epoch: 2
        }
      })
      await flushPromises()
      expect(wrapper.find('[data-node-addr="worker.a"]').text()).toContain('RUNNING')

      // The valid but older QUEUED_SLOT reply now arrives over HTTP and must be a fallback only.
      answered = true
      resolveRespond(json({ accepted: true, auto_resumed: true, status: 'QUEUED_SLOT', epoch: 2 }))
      await flushPromises()

      const nodeCard = wrapper.find('[data-node-addr="worker.a"]')
      expect(nodeCard.text()).toContain('RUNNING')
      expect(nodeCard.text()).not.toContain('QUEUED_SLOT')
      expect(nodeCard.text()).toContain('e2')
    } finally {
      vi.useRealTimers()
    }
  })

  it('QC-007: a failed pending-count request never blocks navigation, and unmount closes the feed', async () => {
    installFetch((url) => {
      if (url.startsWith('/api/v1/runs')) return json({ runs: [] })
      if (url.startsWith('/api/v1/decisions')) return json({ error: 'decisions unavailable' }, 500)
      throw new Error(`unexpected ${url}`)
    })

    navigateTo('/settings')
    const wrapper = mountTracked(App)
    await flushPromises()

    expect(wrapper.find('[data-testid="pending-decisions-badge"]').exists()).toBe(false)

    const decisionsNav = wrapper.findAll('button').find((btn) => btn.text().startsWith('Decisions'))
    expect(decisionsNav).toBeTruthy()
    await decisionsNav!.trigger('click')
    await flushPromises()

    expect(window.location.pathname).toBe('/decisions')
    expect(wrapper.text()).toContain('decisions unavailable')

    wrapper.unmount()
    expect(MockWebSocket.instances[0].close).toHaveBeenCalled()
  })
})
