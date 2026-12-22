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


function rowButtonAt(wrapper: ReturnType<typeof mount>, rowIndex: number, label: string) {
  const row = wrapper.findAll('tbody tr')[rowIndex]
  if (!row) throw new Error(`row ${rowIndex} not found`)
  return row.findAll('button').find((b) => b.text() === label) ?? null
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
    expect(rowButton(wrapper, 'Pause Immediate').attributes('disabled')).toBeDefined()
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
    expect(wrapper.emitted('deleted')).toEqual([['run-1']])
  })

  it('does not emit deleted when the acknowledgement carries a rejection error payload', async () => {
    apiMocks.deleteRun.mockResolvedValue({
      deleted: false,
      status: 'DELETING',
      error_code: 'RUN_NOT_FOUND',
      error_message: 'run run-1 not found'
    })

    const wrapper = await mountView([runSummary()])
    await rowButton(wrapper, 'Delete').trigger('click')
    await flushPromises()

    expect(wrapper.find('.error-banner').text()).toContain('run run-1 not found')
    expect(wrapper.emitted('deleted')).toBeUndefined()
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


describe('RunsView pause and resume', () => {
  it('renders Pause and Pause Immediate for a RUNNING run', async () => {
    const wrapper = await mountView([runSummary({ status: 'RUNNING' })])

    expect(wrapper.text()).toContain('Pause')
    expect(wrapper.text()).toContain('Pause Immediate')
    expect(wrapper.text()).not.toContain('Planned')
    expect(wrapper.text()).not.toContain(['Pause', '(Immediate)'].join(' '))
    expect(rowButtonAt(wrapper, 0, 'Pause')).not.toBeNull()
    expect(rowButtonAt(wrapper, 0, 'Pause Immediate')).not.toBeNull()
    wrapper.unmount()
  })

  it('hides Pause but keeps Pause Immediate for a PAUSING run', async () => {
    const wrapper = await mountView([runSummary({ status: 'PAUSING' })])

    expect(rowButtonAt(wrapper, 0, 'Pause')).toBeNull()
    expect(rowButtonAt(wrapper, 0, 'Pause Immediate')).not.toBeNull()
    wrapper.unmount()
  })

  it('Pause click calls pauseRun without grace', async () => {
    const wrapper = await mountView([runSummary({ status: 'RUNNING' })])

    await rowButtonAt(wrapper, 0, 'Pause')!.trigger('click')
    await flushPromises()

    expect(apiMocks.pauseRun).toHaveBeenCalledTimes(1)
    expect(apiMocks.pauseRun.mock.calls[0]).toHaveLength(1)
    expect(apiMocks.pauseRun).toHaveBeenCalledWith('run-1')
    wrapper.unmount()
  })

  it('Pause Immediate click calls pauseRun with immediate', async () => {
    const wrapper = await mountView([runSummary({ status: 'RUNNING' })])

    await rowButtonAt(wrapper, 0, 'Pause Immediate')!.trigger('click')
    await flushPromises()

    expect(apiMocks.pauseRun).toHaveBeenCalledWith('run-1', { immediate: true })
    wrapper.unmount()
  })

  it('Resume shows queued notice that survives a reload', async () => {
    apiMocks.resumeRun.mockResolvedValue({ queued: true })
    const wrapper = await mountView([runSummary({ status: 'PAUSING' })])

    await rowButtonAt(wrapper, 0, 'Resume')!.trigger('click')
    await flushPromises()

    const notice = wrapper.find('.notice-banner')
    expect(notice.text()).toBe('Resume queued: the run will resume automatically once it is paused')

    // A WebSocket burst schedules another list reload; the informational notice must survive it.
    const handler = apiMocks.connectWS.mock.calls[0][1] as (ev: {
      topic: string
      timestamp: string
      payload: Record<string, unknown>
    }) => void
    handler({ topic: 'sofa.run.events', timestamp: '2026-12-10T00:00:00Z', payload: {} })
    await new Promise((resolve) => setTimeout(resolve, 400))
    await flushPromises()

    expect(apiMocks.listRuns.mock.calls.length).toBeGreaterThanOrEqual(3)
    expect(wrapper.find('.notice-banner').text()).toBe(
      'Resume queued: the run will resume automatically once it is paused'
    )
    expect(wrapper.find('.error-banner').exists()).toBe(false)
    wrapper.unmount()
  })

  it('Resume with undefined response does not throw', async () => {
    apiMocks.resumeRun.mockReturnValue(undefined)
    const wrapper = await mountView([runSummary({ status: 'PAUSING' })])

    await rowButtonAt(wrapper, 0, 'Resume')!.trigger('click')
    await flushPromises()

    expect(wrapper.find('.error-banner').exists()).toBe(false)
    expect(wrapper.find('.notice-banner').exists()).toBe(false)
    wrapper.unmount()
  })

  it('flips a PAUSING row to PAUSED immediately on a WebSocket run_status frame', async () => {
    const wrapper = await mountView([runSummary({ run_id: 'run-pausing', status: 'PAUSING' })])

    const handler = apiMocks.connectWS.mock.calls[0][1] as (ev: {
      topic: string
      type?: string
      run_id?: string
      timestamp: string
      payload: Record<string, unknown>
    }) => void
    handler({
      topic: 'sofa.run.events',
      type: 'run_status:PAUSED',
      run_id: 'run-pausing',
      timestamp: '2026-12-10T00:01:00Z',
      payload: {
        run_id: 'run-pausing',
        namespace: 'default',
        status: 'PAUSED',
        updated_at: '2026-12-10T00:01:00Z'
      }
    })
    await flushPromises()

    expect(wrapper.find('.status-PAUSED').text()).toBe('PAUSED')
    expect(wrapper.find('.status-PAUSING').exists()).toBe(false)
    expect(apiMocks.listRuns).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('ignores a delayed older WebSocket frame and still refreshes the authoritative list', async () => {
    vi.useFakeTimers()
    try {
      const wrapper = await mountView([
        runSummary({
          run_id: 'run-paused',
          status: 'PAUSED',
          updated_at: '2026-12-10T00:02:00Z'
        })
      ])

      const handler = apiMocks.connectWS.mock.calls[0][1] as (ev: {
        topic: string
        type?: string
        run_id?: string
        timestamp: string
        payload: Record<string, unknown>
      }) => void
      handler({
        topic: 'sofa.run.events',
        type: 'run_status:PAUSING',
        run_id: 'run-paused',
        timestamp: '2026-12-10T00:01:00Z',
        payload: {
          run_id: 'run-paused',
          namespace: 'default',
          status: 'PAUSING',
          updated_at: '2026-12-10T00:01:00Z'
        }
      })
      await flushPromises()

      expect(wrapper.find('.status-PAUSED').text()).toBe('PAUSED')
      expect(wrapper.find('.status-PAUSING').exists()).toBe(false)
      await vi.advanceTimersByTimeAsync(1000)
      await flushPromises()
      expect(apiMocks.listRuns.mock.calls.length).toBeGreaterThanOrEqual(2)
      wrapper.unmount()
    } finally {
      vi.useRealTimers()
    }
  })

  it('Pause buttons are gated by status', async () => {
    const wrapper = await mountView([
      runSummary({ run_id: 'run-pending', status: 'PENDING' }),
      runSummary({ run_id: 'run-waiting', status: 'WAITING_HUMAN' }),
      runSummary({ run_id: 'run-paused', status: 'PAUSED' }),
      runSummary({ run_id: 'run-succeeded', status: 'SUCCEEDED' }),
      runSummary({ run_id: 'run-pausing', status: 'PAUSING' })
    ])

    expect(rowButtonAt(wrapper, 0, 'Pause')).not.toBeNull()
    expect(rowButtonAt(wrapper, 0, 'Pause Immediate')).not.toBeNull()
    expect(rowButtonAt(wrapper, 1, 'Pause')).not.toBeNull()
    expect(rowButtonAt(wrapper, 1, 'Pause Immediate')).not.toBeNull()
    expect(rowButtonAt(wrapper, 2, 'Pause')).toBeNull()
    expect(rowButtonAt(wrapper, 2, 'Pause Immediate')).toBeNull()
    expect(rowButtonAt(wrapper, 3, 'Pause')).toBeNull()
    expect(rowButtonAt(wrapper, 3, 'Pause Immediate')).toBeNull()
    expect(rowButtonAt(wrapper, 4, 'Pause')).toBeNull()
    expect(rowButtonAt(wrapper, 4, 'Pause Immediate')).not.toBeNull()
    wrapper.unmount()
  })
})
