import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import type { RunSummary } from '../api/types'

const apiMocks = vi.hoisted(() => ({
  listRuns: vi.fn(),
  connectWS: vi.fn((_runId: string | undefined, _handler: unknown) => ({ close: vi.fn() })),
  deleteRun: vi.fn(),
  pauseRun: vi.fn(),
  resumeRun: vi.fn()
}))

vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>()
  return { ...actual, ...apiMocks }
})

const routerMocks = vi.hoisted(() => ({ navigateTo: vi.fn() }))

vi.mock('../router', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../router')>()
  return { ...actual, ...routerMocks }
})

import RunsView from './RunsView.vue'

function runSummary(overrides: Partial<RunSummary> = {}): RunSummary {
  return {
    run_id: 'run-1',
    namespace: 'default',
    status: 'RUNNING',
    created_at: '2026-12-10T00:00:00Z',
    updated_at: '2026-12-10T00:00:00Z',
    ...overrides
  }
}

afterEach(() => {
  apiMocks.listRuns.mockReset()
  apiMocks.deleteRun.mockReset()
  apiMocks.pauseRun.mockReset()
  apiMocks.resumeRun.mockReset()
  apiMocks.connectWS.mockClear()
  routerMocks.navigateTo.mockReset()
})

async function mountView(runs: RunSummary[]) {
  apiMocks.listRuns.mockResolvedValue(runs)
  const wrapper = mount(RunsView)
  await flushPromises()
  return wrapper
}

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

function rowButton(wrapper: ReturnType<typeof mount>, label: string) {
  const row = wrapper.findAll('tbody tr')[0]
  const btn = row.findAll('button').find((b) => b.text() === label)
  if (!btn) throw new Error(`button ${label} not found`)
  return btn
}

describe('RunsView delete run', () => {
  it('disables the row immediately and flips it to DELETING once acknowledged', async () => {
    const pending = deferred<unknown>()
    apiMocks.deleteRun.mockReturnValue(pending.promise)

    const wrapper = await mountView([runSummary()])
    await rowButton(wrapper, 'Delete').trigger('click')

    // Still awaiting the acknowledgement: the click must already be reflected in the DOM.
    const inFlight = rowButton(wrapper, 'Deleting…')
    expect(inFlight.attributes('disabled')).toBeDefined()
    expect(rowButton(wrapper, 'Pause').attributes('disabled')).toBeDefined()
    expect(rowButton(wrapper, 'Immediate').attributes('disabled')).toBeDefined()
    expect(rowButton(wrapper, 'Resume').attributes('disabled')).toBeDefined()
    expect(apiMocks.deleteRun).toHaveBeenCalledWith('run-1')
    expect(wrapper.text()).not.toContain('DELETING')

    pending.resolve({ deleted: false, status: 'DELETING' })
    await flushPromises()

    expect(wrapper.find('.status-DELETING').text()).toBe('DELETING')
    // The local projection patch means no extra list round trip is needed.
    expect(apiMocks.listRuns).toHaveBeenCalledTimes(1)
    expect(rowButton(wrapper, 'Deleting…').attributes('disabled')).toBeDefined()
  })

  it('removes the row when the acknowledgement reports deleted=true', async () => {
    const pending = deferred<unknown>()
    apiMocks.deleteRun.mockReturnValue(pending.promise)

    const wrapper = await mountView([runSummary()])
    await rowButton(wrapper, 'Delete').trigger('click')
    pending.resolve({ deleted: true, status: 'DELETED' })
    await flushPromises()

    expect(wrapper.text()).not.toContain('run-1')
    expect(wrapper.text()).toContain('No workflow runs found')
  })

  it('surfaces a failure and restores the buttons', async () => {
    const pending = deferred<unknown>()
    apiMocks.deleteRun.mockReturnValue(pending.promise)

    const wrapper = await mountView([runSummary()])
    await rowButton(wrapper, 'Delete').trigger('click')
    pending.reject(new Error('delete run: branch cleanup refused'))
    await flushPromises()

    expect(wrapper.find('.error-banner').text()).toContain('branch cleanup refused')
    expect(rowButton(wrapper, 'Delete').attributes('disabled')).toBeUndefined()
    expect(wrapper.find('.status-DELETING').exists()).toBe(false)
  })

  it('surfaces a degraded acknowledgement warning without blocking the DELETING state', async () => {
    apiMocks.deleteRun.mockResolvedValue({
      deleted: false,
      status: 'DELETING',
      warning: 'durable retry reminder could not be armed'
    })

    const wrapper = await mountView([runSummary()])
    await rowButton(wrapper, 'Delete').trigger('click')
    await flushPromises()

    expect(wrapper.find('.error-banner').text()).toContain('durable retry reminder')
    expect(wrapper.find('.status-DELETING').text()).toBe('DELETING')
  })

  it('skips the debounced WebSocket refresh while a delete is in flight', async () => {
    const pending = deferred<unknown>()
    apiMocks.deleteRun.mockReturnValue(pending.promise)

    const wrapper = await mountView([runSummary()])
    await rowButton(wrapper, 'Delete').trigger('click')

    // Hand the captured `sofa.run.events` handler a frame mid-delete.
    const handler = apiMocks.connectWS.mock.calls[0][1] as (ev: {
      topic: string
      timestamp: string
      payload: Record<string, unknown>
    }) => void
    handler({ topic: 'sofa.run.events', timestamp: '2026-12-10T00:00:00Z', payload: {} })
    await new Promise((resolve) => setTimeout(resolve, 400))
    await flushPromises()

    expect(apiMocks.listRuns).toHaveBeenCalledTimes(1)

    pending.resolve({ deleted: false, status: 'DELETING' })
    await flushPromises()
    expect(wrapper.find('.status-DELETING').text()).toBe('DELETING')
  })
})
