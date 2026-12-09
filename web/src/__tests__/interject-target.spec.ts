import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import NodeInspectorDrawer from '../components/NodeInspectorDrawer.vue'
import { setApiToken } from '../api/client'
import type { ConversationEntry, NodeDetailResponse } from '../api/types'

function entry(
  partial: Partial<ConversationEntry> & { id: string; timeline_seq: number }
): ConversationEntry {
  return {
    epoch: 1,
    kind: 'human_message',
    created_at: '2026-12-01T10:00:00Z',
    ...partial
  }
}

function detail(conversation: ConversationEntry[]): NodeDetailResponse {
  return {
    run_id: 'run-target',
    node_addr: 'worker.a',
    current_epoch: 1,
    status: 'RUNNING',
    manual_paused: false,
    summary: {
      address: 'worker.a',
      canonical_address: 'worker.a',
      kind: 'worker',
      status: 'RUNNING',
      current_epoch: 1
    },
    conversation,
    decision_cards: [],
    pending_unreplied_human_count: 0,
    artifacts: []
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

function emptyNdjson(): Response {
  return { ok: true, status: 200, text: async () => '' } as Response
}

describe('NodeInspectorDrawer interjection target (issue #26)', () => {
  const originalFetch = globalThis.fetch
  let postedBodies: Array<Record<string, unknown>>
  let conversation: ConversationEntry[]

  beforeEach(() => {
    window.sessionStorage.clear()
    window.localStorage.clear()
    setApiToken('target-token')
    postedBodies = []
    conversation = [
      entry({ id: 'c1', timeline_seq: 1, kind: 'human_message', text: 'qc only instruction', target: 'qc' }),
      entry({ id: 'c2', timeline_seq: 2, kind: 'human_message', text: 'plain instruction' })
    ]
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      const method = init?.method ?? 'GET'
      if (url.endsWith('/messages') && method === 'POST') {
        postedBodies.push(JSON.parse(String(init?.body ?? '{}')) as Record<string, unknown>)
        return jsonResponse({ id: 'msg-1', status: 'QUEUED_SLOT' })
      }
      if (url.includes('/logs')) return emptyNdjson()
      if (url === '/api/v1/runs/run-target/nodes/worker.a') return jsonResponse(detail(conversation))
      return jsonResponse({})
    }) as unknown as typeof fetch
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
    vi.restoreAllMocks()
  })

  function mountDrawer() {
    return mount(NodeInspectorDrawer, {
      props: { runId: 'run-target', nodeAddr: 'worker.a', liveLogs: [] }
    })
  }

  it('defaults the interject target select to worker', async () => {
    const wrapper = mountDrawer()
    await flushPromises()

    const select = wrapper.find('[data-testid="interject-target"]')
    expect(select.exists()).toBe(true)
    expect((select.element as HTMLSelectElement).value).toBe('worker')
    wrapper.unmount()
  })

  it('posts the selected target and echoes it in the action status', async () => {
    const wrapper = mountDrawer()
    await flushPromises()

    await wrapper.find('[data-testid="board-message-input"]').setValue('audit the guard')
    await wrapper.find('[data-testid="interject-target"]').setValue('both')
    await wrapper.find('form.interject-form').trigger('submit')
    await flushPromises()

    expect(postedBodies).toHaveLength(1)
    expect(postedBodies[0]).toMatchObject({
      message: 'audit the guard',
      target: 'both',
      wait_for_confirmation: false
    })
    wrapper.unmount()
  })

  it('badges only non-worker human board messages', async () => {
    const wrapper = mountDrawer()
    await flushPromises()

    const badges = wrapper.findAll('.board-tag-target')
    expect(badges).toHaveLength(1)
    expect(badges[0].text()).toBe('qc only')
    wrapper.unmount()
  })
})
