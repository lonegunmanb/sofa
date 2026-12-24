import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import type { NodeDetailResponse, NodeRunSummary } from '../api/types'

const apiMocks = vi.hoisted(() => ({ grantNodeWritablePaths: vi.fn() }))

vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>()
  return { ...actual, grantNodeWritablePaths: apiMocks.grantNodeWritablePaths }
})

import WritablePathsPanel from './WritablePathsPanel.vue'
import {
  isTerminalNodeStatus,
  isWritablePathGrantSettledStatus,
  mergeWritablePaths,
  parseWritablePathInput,
  writablePathGrantEligibility,
  writableScopeKind,
  writableScopeLabel
} from '../lib/writablePaths'

function nodeDetail(overrides: Partial<NodeDetailResponse> = {}): NodeDetailResponse {
  return {
    run_id: 'run-1',
    node_addr: 'worker.a',
    current_epoch: 1,
    status: 'RUNNING',
    manual_paused: false,
    initial_writable_paths: ['src/**'],
    granted_writable_paths: [],
    effective_writable_paths: ['src/**'],
    ...overrides
  }
}

function mountPanel(detail: NodeDetailResponse | null = nodeDetail()) {
  return mount(WritablePathsPanel, {
    props: { runId: 'run-1', nodeAddr: 'worker.a', detail }
  })
}

beforeEach(() => {
  vi.clearAllMocks()
  apiMocks.grantNodeWritablePaths.mockResolvedValue({
    initial_writable_paths: ['src/**'],
    granted_writable_paths: ['docs/**'],
    effective_writable_paths: ['src/**', 'docs/**']
  })
})

describe('writable_paths helpers', () => {
  it('classifies the tri-state scope', () => {
    expect(writableScopeKind(null)).toBe('unrestricted')
    expect(writableScopeKind(undefined)).toBe('unrestricted')
    expect(writableScopeKind([])).toBe('read-only')
    expect(writableScopeKind(['src/**'])).toBe('restricted')
  })

  it('renders human labels for each scope kind', () => {
    expect(writableScopeLabel(null)).toContain('Unrestricted')
    expect(writableScopeLabel([])).toContain('Read-only')
    expect(writableScopeLabel(['src/**', 'docs/**'])).toBe('src/**, docs/**')
  })

  it('parses newline separated globs with trimming and dedupe', () => {
    expect(parseWritablePathInput('')).toEqual([])
    expect(parseWritablePathInput(' \n \r\n ')).toEqual([])
    expect(parseWritablePathInput('src/**\ndocs/**\nsrc/**\n  config/** ')).toEqual([
      'src/**',
      'docs/**',
      'config/**'
    ])
  })

  it('preserves commas inside Go path.Match classes and literal filenames', () => {
    expect(
      parseWritablePathInput('docs/chapter[1,2].md\ndocs/Paris, Texas.md')
    ).toEqual(['docs/chapter[1,2].md', 'docs/Paris, Texas.md'])
  })

  it('classifies grant eligibility across pending, eligible and settled states', () => {
    expect(writablePathGrantEligibility(null)).toBe('pending')
    expect(
      writablePathGrantEligibility({ status: 'PENDING', initial_writable_paths: null })
    ).toBe('pending')
    expect(
      writablePathGrantEligibility({
        status: 'RUNNING',
        initial_writable_paths: null,
        worker_config: { source: 'plan' }
      })
    ).toBe('pending')
    expect(writablePathGrantEligibility({ status: 'RUNNING' })).toBe('pending')
    expect(
      writablePathGrantEligibility({ status: 'RUNNING', initial_writable_paths: [] })
    ).toBe('eligible')
    expect(
      writablePathGrantEligibility({ status: 'RUNNING', initial_writable_paths: null })
    ).toBe('eligible')
    expect(
      writablePathGrantEligibility({ status: 'FALLBACK_TRIGGERED', initial_writable_paths: [] })
    ).toBe('settled')
    expect(isWritablePathGrantSettledStatus('FALLBACK_TRIGGERED')).toBe(true)
  })

  it('treats coordinator projections as not-applicable but dynamic worker instances as eligible', () => {
    expect(
      writablePathGrantEligibility({
        status: 'RUNNING',
        initial_writable_paths: null,
        worker_config: null,
        summary: { kind: 'dynamic_worker' }
      })
    ).toBe('not-applicable')
    expect(
      writablePathGrantEligibility({
        status: 'WAITING_HUMAN',
        initial_writable_paths: null,
        worker_config: null,
        summary: { kind: 'serialized_worker' }
      })
    ).toBe('not-applicable')
    expect(
      writablePathGrantEligibility({
        status: 'RUNNING',
        initial_writable_paths: ['src/**'],
        worker_config: { source: 'dispatch' },
        summary: { kind: 'worker' }
      })
    ).toBe('eligible')
  })

  it('merges path groups preserving order without duplicates', () => {
    expect(
      mergeWritablePaths(['src/**', 'docs/**'], ['docs/**', 'config/**'], null, undefined)
    ).toEqual(['src/**', 'docs/**', 'config/**'])
    expect(mergeWritablePaths([], ['  ', 'src/**'])).toEqual(['src/**'])
  })

  it('identifies terminal node statuses only', () => {
    expect(isTerminalNodeStatus('SUCCEEDED')).toBe(true)
    expect(isTerminalNodeStatus('FAILED')).toBe(true)
    expect(isTerminalNodeStatus('RUNNING')).toBe(false)
    expect(isTerminalNodeStatus('PENDING')).toBe(false)
    expect(isTerminalNodeStatus('WAITING_HUMAN')).toBe(false)
    expect(isTerminalNodeStatus(undefined)).toBe(false)
  })
})

describe('WritablePathsPanel', () => {
  it('renders initial, temporary granted and effective writable paths', () => {
    const wrapper = mountPanel(
      nodeDetail({
        initial_writable_paths: ['src/**'],
        granted_writable_paths: ['docs/**'],
        effective_writable_paths: ['src/**', 'docs/**']
      })
    )

    expect(wrapper.find('[data-testid="initial-writable-paths"]').text()).toContain('src/**')
    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('docs/**')
    const effective = wrapper.find('[data-testid="effective-writable-paths"]').text()
    expect(effective).toContain('src/**')
    expect(effective).toContain('docs/**')
    wrapper.unmount()
  })

  it('renders unrestricted and read-only tri-state labels', () => {
    const unrestricted = mountPanel(
      nodeDetail({
        initial_writable_paths: null,
        granted_writable_paths: [],
        effective_writable_paths: null
      })
    )
    expect(unrestricted.find('[data-testid="initial-writable-paths"]').text()).toContain(
      'Unrestricted'
    )
    expect(unrestricted.find('[data-testid="effective-writable-paths"]').text()).toContain(
      'Unrestricted'
    )
    expect(unrestricted.find('[data-testid="granted-writable-paths"]').text()).toContain('None')
    unrestricted.unmount()

    const readOnly = mountPanel(
      nodeDetail({
        initial_writable_paths: [],
        granted_writable_paths: [],
        effective_writable_paths: []
      })
    )
    expect(readOnly.find('[data-testid="initial-writable-paths"]').text()).toContain('Read-only')
    expect(readOnly.find('[data-testid="effective-writable-paths"]').text()).toContain('Read-only')
    readOnly.unmount()
  })

  it('submits an ad-hoc grant and updates granted/effective from the response', async () => {
    const wrapper = mountPanel()
    const submit = wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]')
    expect(submit.attributes('disabled')).toBeDefined()

    await wrapper.find('[data-testid="ad-hoc-writable-path-input"]').setValue('docs/**\nconfig/**')
    await wrapper.find('[data-testid="ad-hoc-writable-path-reason"]').setValue('unblock docs')
    expect(submit.attributes('disabled')).toBeUndefined()

    await submit.trigger('click')
    await flushPromises()

    expect(apiMocks.grantNodeWritablePaths).toHaveBeenCalledWith('run-1', 'worker.a', {
      paths: ['docs/**', 'config/**'],
      reason: 'unblock docs'
    })
    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('docs/**')
    expect(wrapper.find('[data-testid="effective-writable-paths"]').text()).toContain('docs/**')
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-success"]').exists()).toBe(true)
    expect(wrapper.emitted('granted')).toHaveLength(1)
    wrapper.unmount()
  })

  it('submits comma-bearing globs and filenames verbatim with multi-entry payloads', async () => {
    const wrapper = mountPanel()
    await wrapper
      .find('[data-testid="ad-hoc-writable-path-input"]')
      .setValue('docs/chapter[1,2].md\ndocs/Paris, Texas.md\nsrc/**')
    await wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]').trigger('click')
    await flushPromises()

    expect(apiMocks.grantNodeWritablePaths).toHaveBeenCalledWith('run-1', 'worker.a', {
      paths: ['docs/chapter[1,2].md', 'docs/Paris, Texas.md', 'src/**'],
      reason: undefined
    })
    wrapper.unmount()
  })

  it('omits reason when the reason input is blank', async () => {
    const wrapper = mountPanel()
    await wrapper.find('[data-testid="ad-hoc-writable-path-input"]').setValue('docs/**')
    await wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]').trigger('click')
    await flushPromises()

    expect(apiMocks.grantNodeWritablePaths).toHaveBeenCalledWith('run-1', 'worker.a', {
      paths: ['docs/**'],
      reason: undefined
    })
    wrapper.unmount()
  })

  it('hides the ad-hoc grant form for terminal and fallback-settled nodes', () => {
    for (const status of ['SUCCEEDED', 'FAILED', 'FALLBACK_TRIGGERED'] as const) {
      const wrapper = mountPanel(nodeDetail({ status }))
      expect(wrapper.find('[data-testid="ad-hoc-writable-grant-form"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="ad-hoc-writable-grant-terminal"]').exists()).toBe(true)
      wrapper.unmount()
    }
  })

  it('shows pending/unknown scope without an active form when detail is missing', () => {
    const wrapper = mountPanel(null)
    expect(wrapper.find('[data-testid="initial-writable-paths"]').text()).toContain('Pending')
    expect(wrapper.find('[data-testid="effective-writable-paths"]').text()).toContain('Pending')
    expect(wrapper.find('[data-testid="initial-writable-paths"]').text()).not.toContain(
      'Unrestricted'
    )
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-form"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-pending"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('treats pre-dispatch plan projections and PENDING nodes as pending scope', () => {
    const wrapper = mountPanel(
      nodeDetail({
        status: 'PENDING',
        worker_config: { source: 'plan' },
        initial_writable_paths: null,
        granted_writable_paths: [],
        effective_writable_paths: null
      })
    )
    expect(wrapper.find('[data-testid="initial-writable-paths"]').text()).toContain('Pending')
    expect(wrapper.find('[data-testid="effective-writable-paths"]').text()).toContain('Pending')
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-form"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-pending"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('does not label running or waiting coordinator nodes unrestricted or offer grants', () => {
    for (const [kind, status] of [
      ['dynamic_worker', 'RUNNING'],
      ['serialized_worker', 'WAITING_HUMAN']
    ] as const) {
      const summary: NodeRunSummary = {
        address: `${kind}.fanout`,
        canonical_address: `${kind}.fanout`,
        kind,
        status,
        current_epoch: 1
      }
      const wrapper = mountPanel(
        nodeDetail({
          node_addr: `${kind}.fanout`,
          status,
          summary,
          initial_writable_paths: null,
          granted_writable_paths: [],
          effective_writable_paths: null,
          worker_config: undefined
        })
      )
      const initial = wrapper.find('[data-testid="initial-writable-paths"]').text()
      const effective = wrapper.find('[data-testid="effective-writable-paths"]').text()
      expect(initial).toContain('Not applicable')
      expect(initial).not.toContain('Unrestricted')
      expect(effective).toContain('Not applicable')
      expect(effective).not.toContain('Unrestricted')
      expect(wrapper.find('[data-testid="ad-hoc-writable-grant-form"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="ad-hoc-writable-grant-not-applicable"]').exists()).toBe(
        true
      )
      wrapper.unmount()
    }
  })

  it('replaces an interim grant projection when authoritative detail changes (epoch reset)', async () => {
    const wrapper = mountPanel()
    await wrapper.find('[data-testid="ad-hoc-writable-path-input"]').setValue('docs/**')
    await wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('docs/**')

    await wrapper.setProps({
      detail: nodeDetail({
        current_epoch: 2,
        initial_writable_paths: [],
        granted_writable_paths: [],
        effective_writable_paths: []
      })
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('None')
    expect(wrapper.find('[data-testid="effective-writable-paths"]').text()).toContain('Read-only')
    wrapper.unmount()
  })

  it('replaces an interim grant projection with another client’s authoritative grant', async () => {
    const wrapper = mountPanel()
    await wrapper.find('[data-testid="ad-hoc-writable-path-input"]').setValue('docs/**')
    await wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('docs/**')

    await wrapper.setProps({
      detail: nodeDetail({
        initial_writable_paths: ['src/**'],
        granted_writable_paths: ['pkg/**'],
        effective_writable_paths: ['src/**', 'pkg/**']
      })
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('pkg/**')
    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).not.toContain('docs/**')
    expect(wrapper.find('[data-testid="effective-writable-paths"]').text()).toContain('pkg/**')
    wrapper.unmount()
  })

  it('discards a late grant response after the epoch or selection changed', async () => {
    let resolveGrant!: (value: unknown) => void
    apiMocks.grantNodeWritablePaths.mockImplementationOnce(
      () => new Promise((resolve) => (resolveGrant = resolve))
    )
    const wrapper = mountPanel()
    await wrapper.find('[data-testid="ad-hoc-writable-path-input"]').setValue('docs/**')
    await wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]').trigger('click')

    await wrapper.setProps({
      detail: nodeDetail({
        current_epoch: 2,
        initial_writable_paths: [],
        granted_writable_paths: [],
        effective_writable_paths: []
      })
    })
    resolveGrant({
      initial_writable_paths: [],
      granted_writable_paths: ['docs/**'],
      effective_writable_paths: ['docs/**']
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('None')
    expect(wrapper.find('[data-testid="effective-writable-paths"]').text()).toContain('Read-only')
    expect(wrapper.emitted('granted')).toBeFalsy()
    wrapper.unmount()
  })

  it('reports a completed grant and emits granted when a same-epoch refresh overlaps the POST', async () => {
    let resolveGrant!: (value: unknown) => void
    apiMocks.grantNodeWritablePaths.mockImplementationOnce(
      () => new Promise((resolve) => (resolveGrant = resolve))
    )
    const wrapper = mountPanel()
    await wrapper.find('[data-testid="ad-hoc-writable-path-input"]').setValue('docs/**')
    await wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]').trigger('click')

    // A board event triggers an authoritative GET that returns the pre-commit scope while the
    // POST is still in flight; the node and epoch are unchanged.
    await wrapper.setProps({
      detail: nodeDetail({
        current_epoch: 1,
        initial_writable_paths: ['src/**'],
        granted_writable_paths: [],
        effective_writable_paths: ['src/**']
      })
    })
    resolveGrant({
      initial_writable_paths: ['src/**'],
      granted_writable_paths: ['docs/**'],
      effective_writable_paths: ['src/**', 'docs/**']
    })
    await flushPromises()

    expect(wrapper.emitted('granted')).toHaveLength(1)
    expect(wrapper.emitted('granted')?.[0]?.[0]).toMatchObject({
      granted_writable_paths: ['docs/**']
    })
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-success"]').text()).toContain(
      'docs/**'
    )
    // The stale POST payload must not overwrite the current authoritative snapshot; the parent
    // starts a fresh detail read from the granted event instead.
    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('None')
    expect(wrapper.find('[data-testid="effective-writable-paths"]').text()).not.toContain(
      'docs/**'
    )
    wrapper.unmount()
  })

  it('surfaces a grant rejection after a same-epoch detail refresh', async () => {
    let rejectGrant!: (reason?: unknown) => void
    apiMocks.grantNodeWritablePaths.mockImplementationOnce(
      () => new Promise((_resolve, reject) => (rejectGrant = reject))
    )
    const { ApiError } = await import('../api/client')
    const wrapper = mountPanel()
    await wrapper.find('[data-testid="ad-hoc-writable-path-input"]').setValue('/var/tmp/docs')
    await wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]').trigger('click')

    await wrapper.setProps({
      detail: nodeDetail({
        current_epoch: 1,
        initial_writable_paths: ['src/**'],
        granted_writable_paths: [],
        effective_writable_paths: ['src/**']
      })
    })
    rejectGrant(new ApiError(400, 'Use a workspace-relative path'))
    await flushPromises()

    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-error"]').text()).toContain(
      'Use a workspace-relative path'
    )
    expect(wrapper.emitted('granted')).toBeFalsy()
    wrapper.unmount()
  })

  it('surfaces grant rejection errors without mutating the displayed scope', async () => {
    const { ApiError } = await import('../api/client')
    apiMocks.grantNodeWritablePaths.mockRejectedValueOnce(
      new ApiError(400, 'writable_paths entry "../outside" is not allowed')
    )
    const wrapper = mountPanel(
      nodeDetail({
        initial_writable_paths: [],
        granted_writable_paths: [],
        effective_writable_paths: []
      })
    )

    await wrapper.find('[data-testid="ad-hoc-writable-path-input"]').setValue('../outside')
    await wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-error"]').text()).toContain(
      '../outside'
    )
    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('None')
    expect(wrapper.emitted('granted')).toBeFalsy()
    wrapper.unmount()
  })

  it('resets overrides and input state when the selected node changes', async () => {
    const wrapper = mountPanel()
    await wrapper.find('[data-testid="ad-hoc-writable-path-input"]').setValue('docs/**')
    await wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('docs/**')

    await wrapper.setProps({
      nodeAddr: 'worker.b',
      detail: nodeDetail({
        node_addr: 'worker.b',
        initial_writable_paths: ['pkg/**'],
        granted_writable_paths: [],
        effective_writable_paths: ['pkg/**']
      })
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('None')
    expect(wrapper.find('[data-testid="effective-writable-paths"]').text()).toContain('pkg/**')
    expect(
      (wrapper.find('[data-testid="ad-hoc-writable-path-input"]').element as HTMLTextAreaElement)
        .value
    ).toBe('')
    wrapper.unmount()
  })
})
