import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import type { DecisionCard } from '../api/types'

const mocks = vi.hoisted(() => ({
  listDecisions: vi.fn(),
  getDecision: vi.fn(),
  respondDecision: vi.fn(),
  connectWS: vi.fn(),
  mintDecisionWidgetTicket: vi.fn(),
  wsHandlers: [] as Array<(event: { topic: string; data?: unknown }) => void>
}))

vi.mock('../api/client', () => ({
  listDecisions: mocks.listDecisions,
  getDecision: mocks.getDecision,
  respondDecision: mocks.respondDecision,
  connectWS: mocks.connectWS,
  mintDecisionWidgetTicket: mocks.mintDecisionWidgetTicket,
  buildDecisionWidgetUrl: (runId: string, cardId: string, ticket?: string) =>
    `/api/v1/runs/${runId}/decisions/${cardId}/widget${ticket ? `?ticket=${ticket}` : ''}`
}))

// Imported after the mock so the view resolves the stubbed client module.
const { default: DecisionsView } = await import('./DecisionsView.vue')
const { currentRoute, navigateTo } = await import('../router')

function card(overrides: Partial<DecisionCard> & { card_id: string }): DecisionCard {
  return {
    run_id: 'run-1',
    node_addr: 'worker.a',
    epoch: 1,
    kind: 'request_decision',
    status: 'PENDING',
    question: `Question for ${overrides.card_id}?`,
    context: 'Why it matters.',
    options: ['approve', 'reject'],
    recommended: 'approve',
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...overrides
  }
}

function byTestId(id: string): HTMLElement | null {
  return document.querySelector<HTMLElement>(`[data-testid="${id}"]`)
}

function allByTestId(id: string): HTMLElement[] {
  return Array.from(document.querySelectorAll<HTMLElement>(`[data-testid="${id}"]`))
}

function rowIds(): string[] {
  return Array.from(
    document.querySelectorAll<HTMLElement>('[data-testid^="decision-queue-row-"]')
  ).map((el) => el.getAttribute('data-testid')?.replace('decision-queue-row-', '') ?? '')
}

function cockpitCardId(): string {
  const cockpit = byTestId('decision-cockpit-card')
  return cockpit?.querySelector<HTMLElement>('[data-decision-id]')?.dataset.decisionId ?? ''
}

function pressKey(key: string, target: EventTarget = window) {
  const event = new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true })
  target.dispatchEvent(event)
}

function stubMatchMedia(matches: boolean) {
  const listeners = new Set<(event: MediaQueryListEvent) => void>()
  window.matchMedia = ((query: string) => ({
    matches,
    media: query,
    onchange: null,
    addEventListener: (_name: string, cb: (event: MediaQueryListEvent) => void) => {
      listeners.add(cb)
    },
    removeEventListener: (_name: string, cb: (event: MediaQueryListEvent) => void) => {
      listeners.delete(cb)
    },
    addListener: (cb: (event: MediaQueryListEvent) => void) => listeners.add(cb),
    removeListener: (cb: (event: MediaQueryListEvent) => void) => listeners.delete(cb),
    dispatchEvent: () => false
  })) as unknown as typeof window.matchMedia
}

let wrapper: VueWrapper | null = null

async function mountView() {
  wrapper = mount(DecisionsView, { attachTo: document.body })
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  mocks.wsHandlers.length = 0
  mocks.listDecisions.mockReset().mockResolvedValue([])
  mocks.getDecision.mockReset()
  mocks.respondDecision.mockReset().mockResolvedValue(undefined)
  mocks.mintDecisionWidgetTicket
    .mockReset()
    .mockResolvedValue({ ticket: 'ticket-1', expires_at: '2099-01-01T00:00:00Z' })
  mocks.connectWS.mockReset().mockImplementation((_runId, handler) => {
    mocks.wsHandlers.push(handler)
    return { close: vi.fn(), setTopics: vi.fn() }
  })
  stubMatchMedia(false)
  window.history.replaceState({}, '', '/decisions')
  navigateTo('/decisions')
  vi.useFakeTimers()
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  vi.useRealTimers()
  document.body.innerHTML = ''
})

describe('DecisionsView.vue — single focus cockpit and single iframe cap', () => {
  const widgetCards = () =>
    [1, 2, 3, 4, 5].map((index) =>
      card({
        card_id: `card-${index}`,
        node_addr: `worker.n${index}`,
        has_widget: true,
        priority: index === 1 ? 'P0' : 'P2',
        blocking_count: 6 - index
      })
    )

  it('renders one queue row per card and exactly one cockpit card', async () => {
    mocks.listDecisions.mockResolvedValue(widgetCards())

    await mountView()

    expect(allByTestId('decision-queue-row-card-1')).toHaveLength(1)
    expect(rowIds()).toHaveLength(5)
    expect(allByTestId('decision-cockpit-card')).toHaveLength(1)
    expect(cockpitCardId()).toBe('card-1')
    // Queue rows must stay lightweight: the full 081a card only lives in the cockpit.
    expect(document.querySelectorAll('[data-decision-id]')).toHaveLength(5)
    expect(allByTestId('decision-widget-iframe')).toHaveLength(1)
  })

  it('keeps at most one live sandboxed iframe while switching focus', async () => {
    mocks.listDecisions.mockResolvedValue(widgetCards())

    await mountView()
    await flushPromises()
    expect(allByTestId('decision-widget-iframe')).toHaveLength(1)

    pressKey('j')
    await flushPromises()

    expect(cockpitCardId()).toBe('card-2')
    expect(document.querySelectorAll('[data-testid="decision-widget-iframe"]').length).toBe(1)
  })
})

describe('DecisionsView.vue — triage funnel filters', () => {
  const multiCards = () => [
    card({
      card_id: 'sec-p0',
      run_id: 'run-alpha',
      node_addr: 'worker.s3',
      namespace: 'payments',
      priority: 'P0',
      category: 'security',
      tags: ['s3-zero-cred'],
      blocking_count: 9,
      snapshot: { work_branch: 'feat/rotate-keys' } as DecisionCard['snapshot']
    }),
    card({
      card_id: 'arch-p1',
      run_id: 'run-beta',
      node_addr: 'worker.merge',
      namespace: 'gateway',
      priority: 'P1',
      category: 'architecture',
      tags: ['actor-topology'],
      blocking_count: 2
    }),
    card({
      card_id: 'ux-p2',
      run_id: 'run-gamma',
      node_addr: 'worker.ui',
      namespace: 'dashboard',
      priority: 'P2',
      category: 'product-ux',
      tags: ['canvas'],
      blocking_count: 0
    })
  ]

  it('narrows the queue by namespace pill, priority pill and category chip', async () => {
    mocks.listDecisions.mockResolvedValue(multiCards())

    await mountView()
    expect(rowIds()).toHaveLength(3)

    byTestId('decision-namespace-payments')?.click()
    await flushPromises()
    expect(rowIds()).toEqual(['sec-p0'])

    byTestId('decision-namespace-payments')?.click()
    await flushPromises()
    byTestId('decision-priority-P1')?.click()
    await flushPromises()
    expect(rowIds()).toEqual(['arch-p1'])

    byTestId('decision-priority-ALL')?.click()
    await flushPromises()
    byTestId('decision-category-product-ux')?.click()
    await flushPromises()
    expect(rowIds()).toEqual(['ux-p2'])
  })

  it('searches question, run id, node address, tag and work branch', async () => {
    mocks.listDecisions.mockResolvedValue(multiCards())

    await mountView()
    const search = byTestId('decision-search') as HTMLInputElement

    for (const [needle, expected] of [
      ['run-beta', ['arch-p1']],
      ['worker.s3', ['sec-p0']],
      ['canvas', ['ux-p2']],
      ['feat/rotate-keys', ['sec-p0']],
      ['Question for ux-p2', ['ux-p2']]
    ] as Array<[string, string[]]>) {
      search.value = needle
      search.dispatchEvent(new Event('input'))
      await flushPromises()
      expect(rowIds()).toEqual(expected)
    }
  })

  it('sorts by priority, then blast radius, then age', async () => {
    mocks.listDecisions.mockResolvedValue([
      card({ card_id: 'p2-old', priority: 'P2', blocking_count: 5, created_at: '2020-01-01T00:00:00Z' }),
      card({ card_id: 'p0-small', priority: 'P0', blocking_count: 1 }),
      card({ card_id: 'p0-big', priority: 'P0', blocking_count: 8 }),
      card({ card_id: 'p1-mid', priority: 'P1', blocking_count: 3 })
    ])

    await mountView()

    expect(rowIds()).toEqual(['p0-big', 'p0-small', 'p1-mid', 'p2-old'])
  })
})

describe('DecisionsView.vue — funnel changes re-anchor the cockpit', () => {
  // QC-001: a funnel must never strand the cockpit on a card the operator just filtered away.
  const funnelCards = () => [
    card({
      card_id: 'sec-p0',
      namespace: 'payments',
      priority: 'P0',
      category: 'security',
      tags: ['s3-zero-cred'],
      blocking_count: 9
    }),
    card({
      card_id: 'arch-p1',
      namespace: 'gateway',
      priority: 'P1',
      category: 'architecture',
      tags: ['actor-topology'],
      blocking_count: 2
    }),
    card({
      card_id: 'ux-p2',
      namespace: 'dashboard',
      priority: 'P2',
      category: 'product-ux',
      tags: ['canvas'],
      blocking_count: 0
    })
  ]

  it('moves the cockpit to the first remaining card when a pill excludes the focused one', async () => {
    mocks.listDecisions.mockResolvedValue(funnelCards())

    await mountView()
    byTestId('decision-queue-row-ux-p2')?.click()
    await flushPromises()
    expect(cockpitCardId()).toBe('ux-p2')

    byTestId('decision-namespace-payments')?.click()
    await flushPromises()

    expect(rowIds()).toEqual(['sec-p0'])
    expect(allByTestId('decision-cockpit-card')).toHaveLength(1)
    expect(cockpitCardId()).toBe('sec-p0')
    expect(document.querySelector('[data-testid="decision-empty"]')).toBeNull()
    expect(currentRoute.value.decisionId).toBe('sec-p0')
    expect(window.location.pathname).toBe('/decisions/sec-p0')
  })

  it('re-anchors after a search and a category chip exclude the focused card', async () => {
    mocks.listDecisions.mockResolvedValue(funnelCards())

    await mountView()
    byTestId('decision-queue-row-sec-p0')?.click()
    await flushPromises()
    expect(cockpitCardId()).toBe('sec-p0')

    const search = byTestId('decision-search') as HTMLInputElement
    search.value = 'canvas'
    search.dispatchEvent(new Event('input'))
    await flushPromises()

    expect(rowIds()).toEqual(['ux-p2'])
    expect(cockpitCardId()).toBe('ux-p2')
    expect(currentRoute.value.decisionId).toBe('ux-p2')

    search.value = ''
    search.dispatchEvent(new Event('input'))
    await flushPromises()
    byTestId('decision-category-architecture')?.click()
    await flushPromises()

    expect(rowIds()).toEqual(['arch-p1'])
    expect(cockpitCardId()).toBe('arch-p1')
    expect(window.location.pathname).toBe('/decisions/arch-p1')
  })

  it('clears the cockpit and the URL when the funnel empties the queue', async () => {
    mocks.listDecisions.mockResolvedValue(funnelCards())

    await mountView()
    byTestId('decision-queue-row-ux-p2')?.click()
    await flushPromises()
    expect(currentRoute.value.decisionId).toBe('ux-p2')

    const search = byTestId('decision-search') as HTMLInputElement
    search.value = 'no-such-decision-anywhere'
    search.dispatchEvent(new Event('input'))
    await flushPromises()

    expect(rowIds()).toEqual([])
    expect(allByTestId('decision-cockpit-card')).toHaveLength(0)
    expect(byTestId('decision-empty')).toBeTruthy()
    expect(currentRoute.value.decisionId).toBeUndefined()
    expect(window.location.pathname).toBe('/decisions')
    expect(window.location.search).toBe('')
  })
})

describe('DecisionsView.vue — keyboard navigation', () => {
  const threeCards = () => [
    card({ card_id: 'card-1', node_addr: 'worker.a', priority: 'P0', blocking_count: 3 }),
    card({ card_id: 'card-2', node_addr: 'worker.b', priority: 'P1', blocking_count: 2 }),
    card({ card_id: 'card-3', node_addr: 'worker.c', priority: 'P2', blocking_count: 1 })
  ]

  it('moves focus with j/k and mirrors it into the URL', async () => {
    mocks.listDecisions.mockResolvedValue(threeCards())

    await mountView()
    expect(cockpitCardId()).toBe('card-1')

    pressKey('j')
    await flushPromises()
    expect(cockpitCardId()).toBe('card-2')
    expect(window.location.pathname).toBe('/decisions/card-2')
    expect(window.location.search).toBe('?run=run-1&node=worker.b')
    expect(currentRoute.value.decisionId).toBe('card-2')

    pressKey('j')
    await flushPromises()
    expect(cockpitCardId()).toBe('card-3')

    pressKey('k')
    await flushPromises()
    expect(cockpitCardId()).toBe('card-2')
    expect(currentRoute.value.decisionId).toBe('card-2')
  })

  it('never steals j/k from a textarea or a modifier chord', async () => {
    mocks.listDecisions.mockResolvedValue(threeCards())

    await mountView()
    const textarea = byTestId('feedback-card-1') as HTMLTextAreaElement
    expect(textarea).toBeTruthy()

    pressKey('j', textarea)
    await flushPromises()
    expect(cockpitCardId()).toBe('card-1')

    pressKey('j', byTestId('decision-search') as HTMLElement)
    await flushPromises()
    expect(cockpitCardId()).toBe('card-1')
  })
})

describe('DecisionsView.vue — WebSocket refreshes never steal focus or drafts', () => {
  it('keeps the draft and the focus while surfacing new P0 work', async () => {
    const initial = [
      card({ card_id: 'card-1', priority: 'P1', blocking_count: 2 }),
      card({ card_id: 'card-2', priority: 'P2', blocking_count: 1 })
    ]
    mocks.listDecisions.mockResolvedValueOnce(initial).mockResolvedValue([
      card({ card_id: 'card-new', priority: 'P0', blocking_count: 7 }),
      ...initial
    ])

    await mountView()
    const textarea = byTestId('feedback-card-1') as HTMLTextAreaElement
    textarea.value = 'half typed reasoning'
    textarea.dispatchEvent(new Event('input', { bubbles: true }))
    await flushPromises()

    expect(mocks.wsHandlers.length).toBeGreaterThan(0)
    mocks.wsHandlers[0]({ topic: 'sofa.run.events', data: {} })
    await vi.advanceTimersByTimeAsync(300)
    await flushPromises()

    expect(rowIds()[0]).toBe('card-new')
    expect(cockpitCardId()).toBe('card-1')
    expect((byTestId('feedback-card-1') as HTMLTextAreaElement).value).toBe('half typed reasoning')
    expect(byTestId('decision-new-cards-banner')?.textContent).toContain('1')
  })
})

describe('DecisionsView.vue — submit and next, DAG jump', () => {
  it('submits the focused card and advances to the next pending one', async () => {
    mocks.listDecisions
      .mockResolvedValueOnce([
        card({ card_id: 'card-1', priority: 'P0', blocking_count: 3 }),
        card({ card_id: 'card-2', priority: 'P0', blocking_count: 2 })
      ])
      .mockResolvedValue([card({ card_id: 'card-2', priority: 'P0', blocking_count: 2 })])

    await mountView()
    byTestId('submit-decision-card-1')?.click()
    await flushPromises()

    expect(mocks.respondDecision).toHaveBeenCalledTimes(1)
    expect(mocks.respondDecision.mock.calls[0][0]).toBe('card-1')
    expect(cockpitCardId()).toBe('card-2')
    expect(currentRoute.value.decisionId).toBe('card-2')
  })

  it('jumps to the DAG node of the focused card', async () => {
    mocks.listDecisions.mockResolvedValue([
      card({ card_id: 'card-1', run_id: 'run-9', node_addr: 'dynamic_worker.slice["a/b"]' })
    ])

    await mountView()
    byTestId('goto-dag-node')?.click()
    await flushPromises()

    expect(window.location.pathname + window.location.search).toBe(
      `/runs/run-9?node=${encodeURIComponent('dynamic_worker.slice["a/b"]')}`
    )
  })

  it('copies the share link of the focused card', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText }
    })
    mocks.listDecisions.mockResolvedValue([
      card({ card_id: 'card-1', run_id: 'run-9', node_addr: 'worker.a' })
    ])

    await mountView()
    byTestId('copy-decision-link')?.click()
    await flushPromises()

    expect(writeText).toHaveBeenCalledWith(
      `${window.location.origin}/decisions/card-1?run=run-9&node=worker.a`
    )
  })
})

describe('DecisionsView.vue — pinned deep link to an answered card', () => {
  it('fetches the pinned card once and renders it read-only next to the untouched queue', async () => {
    navigateTo('/decisions/dec-answered?run=run-9&node=worker.a')
    mocks.listDecisions.mockResolvedValue([
      card({ card_id: 'card-1' }),
      card({ card_id: 'card-2' })
    ])
    mocks.getDecision.mockResolvedValue(
      card({
        card_id: 'dec-answered',
        run_id: 'run-9',
        node_addr: 'worker.a',
        status: 'ANSWERED',
        selected_option: 'approve',
        answered_at: '2026-01-02T00:00:00Z'
      })
    )

    await mountView()
    await flushPromises()

    expect(mocks.getDecision).toHaveBeenCalledTimes(1)
    expect(mocks.getDecision).toHaveBeenCalledWith('dec-answered', {
      runId: 'run-9',
      nodeAddr: 'worker.a'
    })
    expect(byTestId('decision-deeplink-banner')).toBeTruthy()
    expect(byTestId('decision-cockpit-pinned')).toBeTruthy()
    expect(byTestId('decision-cockpit-pinned')?.textContent).toContain('dec-answered')
    expect(rowIds()).toEqual(['card-1', 'card-2'])

    const back = byTestId('decision-deeplink-back') as HTMLButtonElement
    back.click()
    await flushPromises()

    expect(byTestId('decision-deeplink-banner')).toBeNull()
    expect(cockpitCardId()).toBe('card-1')
  })
})

describe('DecisionsView.vue — narrow master-detail panes', () => {
  const twoCards = () => [card({ card_id: 'card-1' }), card({ card_id: 'card-2' })]

  it('starts on the list, opens the tapped card and returns via the mobile nav', async () => {
    stubMatchMedia(true)
    mocks.listDecisions.mockResolvedValue(twoCards())

    await mountView()

    expect(byTestId('decision-queue')).toBeTruthy()
    expect(byTestId('decision-cockpit')).toBeNull()

    allByTestId('decision-queue-row-card-1')[0].click()
    await flushPromises()

    expect(byTestId('decision-cockpit')).toBeTruthy()
    expect(cockpitCardId()).toBe('card-1')
    expect(byTestId('mobile-decision-nav')).toBeTruthy()

    byTestId('mobile-decision-back')?.click()
    await flushPromises()

    expect(byTestId('decision-cockpit')).toBeNull()
    expect(byTestId('decision-queue')).toBeTruthy()
  })

  it('opens a deep link directly on the detail pane', async () => {
    stubMatchMedia(true)
    navigateTo('/decisions/card-2?run=run-1')
    mocks.listDecisions.mockResolvedValue(twoCards())

    await mountView()

    expect(byTestId('decision-cockpit')).toBeTruthy()
    expect(cockpitCardId()).toBe('card-2')
  })
})
