import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import type { WorkerView } from '../../api/types'
import WorkersView from '../WorkersView.vue'

const shutdownTaint = 'nib.system/shutting-down'
const manualTaint = `${shutdownTaint}-manual`
const ids = ['shutdown-busy', 'shutdown-idle', 'manual-maintenance', 'clean-worker'] as const
type WorkerID = typeof ids[number]

let previousTheme: string | null
let wrapper: VueWrapper | undefined

beforeEach(() => {
  previousTheme = document.documentElement.getAttribute('data-theme')
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  vi.unstubAllGlobals()
  if (previousTheme === null) document.documentElement.removeAttribute('data-theme')
  else document.documentElement.setAttribute('data-theme', previousTheme)
})

function worker(process_id: WorkerID, taints: string[], active_slots: number): WorkerView {
  return {
    process_id,
    app_id: 'shared-worker-app',
    status: 'HEALTHY',
    allow_host_sandbox: false,
    attributes: { hostname: `${process_id}-host`, os: 'linux', arch: 'amd64' },
    resources: {
      total_milli_cpu: 1000, allocatable_milli_cpu: 1000, used_milli_cpu: 0,
      total_memory_bytes: 1073741824, allocatable_memory_bytes: 1073741824, used_memory_bytes: 0,
      active_slots, max_concurrency: 4
    },
    active_leases: [],
    devices: [],
    taints
  }
}

async function mountFleet() {
  const fleet = [
    worker('shutdown-busy', [shutdownTaint, 'upgrading'], 1),
    worker('shutdown-idle', [shutdownTaint], 0),
    worker('manual-maintenance', [manualTaint], 1),
    worker('clean-worker', [], 0)
  ]
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    if (input === '/api/v1/workers' && (!init?.method || init.method === 'GET')) {
      return Response.json({ workers: fleet, pending_queue_depth: 0, pending_claims: [] })
    }
    if (input === '/api/v1/workers/manual-maintenance/taints' && init?.method === 'PATCH') {
      const body = JSON.parse(String(init.body)) as { add: string[] }
      const previous = fleet[2].taints ?? []
      fleet[2].taints = [...previous, ...body.add]
      return Response.json({
        process_id: fleet[2].process_id, status: 'HEALTHY', taints: fleet[2].taints,
        previous_taints: previous, active_slots: 1, max_concurrency: 4, drained: false
      })
    }
    return Response.json({ error: 'unexpected request' }, { status: 404 })
  })
  vi.stubGlobal('fetch', fetchMock)
  const view = mount(WorkersView, { attachTo: document.body })
  wrapper = view
  await flushPromises()
  return { view, fetchMock }
}

function card(view: VueWrapper, id: WorkerID) {
  return view.get(`[data-testid="worker-card-${id}"]`)
}

function badgeLabels(view: VueWrapper, id: WorkerID) {
  return card(view, id).findAll('span').filter(span => span.text() === 'Shutting Down' && span.isVisible())
}

describe('WorkersView shutdown taint', () => {
  it('shows Shutting Down only for the exact system taint in dark and light themes', async () => {
    document.documentElement.setAttribute('data-theme', 'dark')
    const { view } = await mountFleet()
    for (const theme of ['dark', 'light']) {
      document.documentElement.setAttribute('data-theme', theme)
      await nextTick()
      for (const id of ids) {
        expect(badgeLabels(view, id), `${theme}: ${id}`).toHaveLength(id.startsWith('shutdown-') ? 1 : 0)
      }
    }
  })

  it('keeps DEAD status without a current-tense Shutting Down badge while preserving the taint', async () => {
    const dead: WorkerView = {
      ...worker('shutdown-idle', [shutdownTaint], 0),
      process_id: 'dead-draining',
      status: 'DEAD'
    }
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (input === '/api/v1/workers' && (!init?.method || init.method === 'GET')) {
        return Response.json({ workers: [dead], pending_queue_depth: 0, pending_claims: [] })
      }
      return Response.json({ error: 'unexpected request' }, { status: 404 })
    })
    vi.stubGlobal('fetch', fetchMock)
    const view = mount(WorkersView, { attachTo: document.body })
    wrapper = view
    await flushPromises()
    const deadCard = view.get('[data-testid="worker-card-dead-draining"]')
    expect(deadCard.text()).toContain('DEAD')
    expect(deadCard.get('[data-testid="worker-taints"]').text()).toContain(shutdownTaint)
    expect(deadCard.find('[data-testid="worker-shutting-down-badge"]').exists()).toBe(false)
  })

  it('preserves the taint filter and scopes an editor write to the selected worker', async () => {
    document.documentElement.setAttribute('data-theme', 'dark')
    const { view, fetchMock } = await mountFleet()
    const filter = view.get('[data-testid="taint-filter"]')
    const visible = () => ids.filter(id => view.find(`[data-testid="worker-card-${id}"]`).exists())
    await filter.setValue('untainted')
    expect(visible()).toEqual(['clean-worker'])
    await filter.setValue('tainted')
    expect(visible()).toEqual(['shutdown-busy', 'shutdown-idle', 'manual-maintenance'])

    const manual = card(view, 'manual-maintenance')
    expect(manual.get('[data-testid="worker-draining-badge"]').text()).toContain('Draining')
    await manual.get('[data-testid="open-add-taint"]').trigger('click')
    const input = manual.get('[data-testid="add-taint-input"]')
    await input.setValue('canary')
    document.documentElement.setAttribute('data-theme', 'light')
    await input.trigger('keydown', { key: 'Enter' })
    await flushPromises()
    const patches = fetchMock.mock.calls.filter(([, options]) => options?.method === 'PATCH')
    expect(patches).toHaveLength(1)
    expect(patches[0][0]).toBe('/api/v1/workers/manual-maintenance/taints')
    expect(JSON.parse(String(patches[0][1]?.body))).toEqual({ add: ['canary'] })
    expect(manual.get('[data-testid="worker-taints"]').text()).toContain('canary')
    expect(card(view, 'shutdown-busy').get('[data-testid="worker-taints"]').text()).not.toContain('canary')

    await filter.setValue('drained')
    expect(visible()).toEqual(['shutdown-idle'])
  })
})
