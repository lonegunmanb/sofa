import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import RunSideDrawer from './RunSideDrawer.vue'
import RunDetailView from '../views/RunDetailView.vue'
import {
  deleteVar,
  forkRun,
  getRunVars,
  listVars,
  upsertVars
} from '../api/client'
import { navigateTo } from '../router'
import type { RunVariableItemView, RunVariablesResponse } from '../api/types'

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
}

type FetchHandler = (url: string, init: RequestInit | undefined) => Response

interface Call {
  url: string
  method: string
  body?: string
}

let calls: Call[] = []

function jsonOk(body: unknown, status = 200): Response {
  return {
    ok: true,
    status,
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

function installFetch(handler: FetchHandler) {
  globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input)
    calls.push({
      url,
      method: init?.method ?? 'GET',
      body: typeof init?.body === 'string' ? init.body : undefined
    })
    return handler(url, init)
  }) as unknown as typeof fetch
}

function callsTo(predicate: (call: Call) => boolean): Call[] {
  return calls.filter(predicate)
}

function variable(overrides: Partial<RunVariableItemView> = {}): RunVariableItemView {
  return {
    name: 'app_name',
    kind: 'string',
    type_expr: 'string',
    sensitive: false,
    nullable: false,
    has_default: false,
    is_set: true,
    source_scope: 'plan_snapshot',
    ...overrides
  }
}

function varsResponse(vars: RunVariableItemView[]): RunVariablesResponse {
  return { run_id: 'run-1', namespace: 'default', vars }
}

function runDetail() {
  return {
    run_id: 'run-1',
    namespace: 'default',
    status: 'RUNNING',
    manual_paused: false,
    created_at: '2026-12-04T09:59:00Z',
    updated_at: '2026-12-04T10:00:00Z',
    nodes: [],
    outputs: {
      artifact_url: { name: 'artifact_url', sensitive: false, value: 'https://example.test/a' }
    }
  }
}

describe('079 client SDK contracts', () => {
  const originalFetch = globalThis.fetch

  beforeEach(() => {
    calls = []
    window.sessionStorage.clear()
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
    vi.restoreAllMocks()
  })

  it('getRunVars GETs the encoded run vars path', async () => {
    installFetch((url) => {
      if (url === '/api/v1/runs/run%2F1/vars') return jsonOk({ run_id: 'run/1', namespace: 'default', vars: [] })
      throw new Error(`unexpected ${url}`)
    })
    const result = await getRunVars('run/1')
    expect(result.run_id).toBe('run/1')
    expect(calls.map((c) => `${c.method} ${c.url}`)).toEqual(['GET /api/v1/runs/run%2F1/vars'])
  })

  it('listVars builds the scope query and unwraps vars', async () => {
    installFetch(() => jsonOk({ vars: [{ name: 'a', sensitive: false, is_set: true }] }))
    const rows = await listVars('namespace')
    expect(rows).toHaveLength(1)
    expect(calls[0].url).toBe('/api/v1/vars?scope=namespace&namespace=default')

    await listVars('run', { runId: 'run-1' })
    expect(calls[1].url).toBe('/api/v1/vars?scope=run&run_id=run-1')

    await listVars('global')
    expect(calls[2].url).toBe('/api/v1/vars?scope=global')
  })

  it('upsertVars PUTs scope + entries and adds run_id only for the run scope', async () => {
    installFetch(() => jsonOk({ updated: ['a'] }))
    await upsertVars('global', [{ name: 'a', value: 'x', sensitive: false }])
    expect(calls[0].method).toBe('PUT')
    expect(calls[0].url).toBe('/api/v1/vars')
    expect(JSON.parse(calls[0].body!)).toEqual({
      scope: 'global',
      entries: [{ name: 'a', value: 'x', sensitive: false }]
    })

    await upsertVars('run', [{ name: 'a', value: 'x', sensitive: true }], { runId: 'run-1' })
    expect(JSON.parse(calls[1].body!)).toEqual({
      scope: 'run',
      run_id: 'run-1',
      entries: [{ name: 'a', value: 'x', sensitive: true }]
    })

    await upsertVars('namespace', [{ name: 'a', value: 1, sensitive: false }], { namespace: 'team' })
    expect(JSON.parse(calls[2].body!)).toEqual({
      scope: 'namespace',
      namespace: 'team',
      entries: [{ name: 'a', value: 1, sensitive: false }]
    })
  })

  it('deleteVar DELETEs the encoded name with the scope query', async () => {
    installFetch(() => jsonOk({ deleted: true }))
    await deleteVar('my key/1', 'namespace')
    expect(calls[0].method).toBe('DELETE')
    expect(calls[0].url).toBe('/api/v1/vars/my%20key%2F1?scope=namespace&namespace=default')
  })

  it('forkRun POSTs the exact payload shape', async () => {
    installFetch(() => jsonOk({ run_id: 'run-forked-2', namespace: 'default', status: 'PENDING', plan_sha256: 'abc' }, 201))
    const resp = await forkRun('run-1', {
      namespace: 'default',
      persist_scope: 'namespace',
      vars: { parallelism: 8 },
      new_custom: [{ name: 'extra', value: 'x', sensitive: false }]
    })
    expect(resp.run_id).toBe('run-forked-2')
    expect(calls[0].method).toBe('POST')
    expect(calls[0].url).toBe('/api/v1/runs/run-1/fork')
    expect(JSON.parse(calls[0].body!)).toEqual({
      namespace: 'default',
      persist_scope: 'namespace',
      vars: { parallelism: 8 },
      new_custom: [{ name: 'extra', value: 'x', sensitive: false }]
    })
  })
})

describe('RunSideDrawer', () => {
  const originalFetch = globalThis.fetch
  const originalWS = globalThis.WebSocket

  beforeEach(() => {
    calls = []
    MockWebSocket.instances = []
    window.sessionStorage.clear()
    window.localStorage.clear()
    globalThis.WebSocket = MockWebSocket as unknown as typeof WebSocket
    navigateTo('/')
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
    globalThis.WebSocket = originalWS
    vi.restoreAllMocks()
  })

  it('first paint makes zero vars requests; activating the tab fetches once and caches', async () => {
    installFetch((url) => {
      if (url === '/api/v1/runs/run-1') return jsonOk(runDetail())
      if (url === '/api/v1/runs/run-1?reveal_sensitive=true') return jsonOk(runDetail())
      if (url === '/api/v1/runs/run-1/vars') return jsonOk(varsResponse([variable()]))
      throw new Error(`unexpected ${url}`)
    })

    const wrapper = mount(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()

    expect(callsTo((c) => c.url === '/api/v1/runs/run-1')).toHaveLength(1)
    expect(callsTo((c) => c.url.includes('/vars'))).toHaveLength(0)

    await wrapper.find('[data-testid="drawer-tab-vars"]').trigger('click')
    await flushPromises()
    expect(callsTo((c) => c.url === '/api/v1/runs/run-1/vars')).toHaveLength(1)

    await wrapper.find('[data-testid="drawer-tab-outputs"]').trigger('click')
    await flushPromises()
    await wrapper.find('[data-testid="drawer-tab-vars"]').trigger('click')
    await flushPromises()
    expect(callsTo((c) => c.url === '/api/v1/runs/run-1/vars')).toHaveLength(1)

    const reveal = wrapper.find('[data-testid="toggle-sensitive"]')
    expect(reveal.exists()).toBe(true)
    await reveal.trigger('click')
    await flushPromises()
    expect(calls.some((c) => c.url === '/api/v1/runs/run-1?reveal_sensitive=true')).toBe(true)

    wrapper.unmount()
  })

  it('renders typed controls and blocks invalid complex JSON locally', async () => {
    let putCalls = 0
    installFetch((url, init) => {
      if (url === '/api/v1/runs/run-1/vars') {
        return jsonOk(
          varsResponse([
            variable({ name: 'app_name', kind: 'string', value: 'sofa' }),
            variable({ name: 'parallelism', kind: 'number', type_expr: 'number', value: 2 }),
            variable({ name: 'dry_run', kind: 'bool', type_expr: 'bool', value: false }),
            variable({ name: 'matrix', kind: 'complex', type_expr: 'any', value: { a: 1 } }),
            variable({ name: 'work_api_key', kind: 'string', sensitive: true, is_set: true, value: undefined })
          ])
        )
      }
      if (url === '/api/v1/vars' && init?.method === 'PUT') {
        putCalls += 1
        return jsonOk({ updated: [] })
      }
      throw new Error(`unexpected ${url}`)
    })

    const wrapper = mount(RunSideDrawer, {
      props: { runId: 'run-1', namespace: 'default', initialTab: 'vars', initialExpanded: true }
    })
    await flushPromises()

    expect((wrapper.find('[data-testid="var-input-string-app_name"]').element as HTMLInputElement).value).toBe('sofa')
    expect(wrapper.find('[data-testid="var-input-number-parallelism"]').attributes('type')).toBe('number')
    expect(wrapper.find('[data-testid="var-toggle-bool-dry_run"]').text()).toContain('false')
    const complex = wrapper.find('[data-testid="var-input-complex-matrix"]')
    expect(complex.element.tagName).toBe('TEXTAREA')
    expect((complex.element as HTMLTextAreaElement).value).toContain('"a": 1')
    expect(wrapper.find('[data-testid="masked-secret-placeholder"]').text()).toBe('••••••••••••')

    await complex.setValue('{not json')
    await wrapper.find('[data-testid="save-vars"]').trigger('click')
    await flushPromises()
    expect(putCalls).toBe(0)
    expect(wrapper.find('[data-testid="var-error-matrix"]').text()).toContain('JSON')

    await complex.setValue('{"a": 2}')
    await wrapper.find('[data-testid="save-vars"]').trigger('click')
    await flushPromises()
    expect(putCalls).toBe(1)
    const put = calls.find((c) => c.url === '/api/v1/vars')!
    expect(JSON.parse(put.body!).entries).toEqual(
      expect.arrayContaining([{ name: 'matrix', value: { a: 2 }, sensitive: false }])
    )

    wrapper.unmount()
  })

  it('keeps sensitive values zero-clue, toggles reveal, writes once and burns the draft', async () => {
    installFetch((url) => {
      if (url === '/api/v1/runs/run-1/vars') {
        return jsonOk(
          varsResponse([
            variable({ name: 'app_name', kind: 'string', value: 'sofa' }),
            variable({ name: 'work_api_key', kind: 'string', sensitive: true, is_set: true, value: undefined })
          ])
        )
      }
      if (url === '/api/v1/vars') return jsonOk({ updated: ['work_api_key'] })
      throw new Error(`unexpected ${url}`)
    })

    const wrapper = mount(RunSideDrawer, {
      props: { runId: 'run-1', namespace: 'default', initialTab: 'vars', initialExpanded: true }
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="masked-secret-placeholder"]').text()).toBe('••••••••••••')
    expect(wrapper.text()).toContain('已设置 · 只写保护')
    expect(wrapper.find('[data-testid="secret-input-work_api_key"]').exists()).toBe(false)
    expect(wrapper.html()).not.toContain('sk-new-secret-999')

    await wrapper.find('[data-testid="btn-edit-secret-work_api_key"]').trigger('click')
    await flushPromises()

    const secret = wrapper.find('[data-testid="secret-input-work_api_key"]')
    expect(secret.exists()).toBe(true)
    expect(secret.attributes('type')).toBe('password')
    expect(secret.attributes('autocomplete')).toBe('off')

    await secret.setValue('sk-new-secret-999')
    await wrapper.find('[data-testid="btn-toggle-reveal-work_api_key"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="secret-input-work_api_key"]').attributes('type')).toBe('text')
    await wrapper.find('[data-testid="btn-toggle-reveal-work_api_key"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="secret-input-work_api_key"]').attributes('type')).toBe('password')

    await wrapper.find('[data-testid="save-vars"]').trigger('click')
    await flushPromises()

    const put = calls.find((c) => c.url === '/api/v1/vars' && c.method === 'PUT')!
    expect(put).toBeDefined()
    const entries = JSON.parse(put.body!).entries as Array<{ name: string; value: unknown }>
    expect(entries).toEqual(
      expect.arrayContaining([{ name: 'work_api_key', value: 'sk-new-secret-999', sensitive: true }])
    )
    expect(wrapper.html()).not.toContain('sk-new-secret-999')
    expect(wrapper.find('[data-testid="secret-input-work_api_key"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="masked-secret-placeholder"]').text()).toBe('••••••••••••')
    expect(wrapper.text()).toContain('已设置 · 只写保护')

    wrapper.unmount()
  })

  it('never renders a sensitive custom draft in a plaintext control and omits it when empty', async () => {
    let forkBody: Record<string, unknown> | null = null
    installFetch((url, init) => {
      if (url === '/api/v1/runs/run-1/vars') return jsonOk(varsResponse([]))
      if (url === '/api/v1/runs/run-1/fork' && init?.method === 'POST') {
        forkBody = JSON.parse(String(init.body)) as Record<string, unknown>
        return jsonFail(422, { error: 'no vars supplied' })
      }
      throw new Error(`unexpected ${url}`)
    })

    const wrapper = mount(RunSideDrawer, {
      props: { runId: 'run-1', namespace: 'default', initialTab: 'vars', initialExpanded: true }
    })
    await flushPromises()

    await wrapper.find('[data-testid="add-custom-var"]').trigger('click')
    await flushPromises()
    await wrapper.find('[data-testid="custom-var-name-1"]').setValue('custom_secret')
    await wrapper.find('[data-testid="custom-var-value-1"]').setValue('plain-before')
    await flushPromises()

    // Ordinary text control while the row is not flagged sensitive.
    expect(wrapper.find('[data-testid="custom-var-value-1"]').attributes('type')).toBe('text')

    await wrapper.find('[data-testid="custom-var-sensitive-1"]').setValue(true)
    await flushPromises()

    // Flagging sensitive swaps the control for the password-by-default secret input.
    expect(wrapper.find('[data-testid="custom-var-value-1"]').exists()).toBe(false)
    const input = wrapper.find('[data-testid="custom-secret-input-1"]')
    expect(input.exists()).toBe(true)
    expect(input.attributes('type')).toBe('password')
    expect(input.attributes('autocomplete')).toBe('off')
    // Any value typed before the flag moved into the protected draft, not a plaintext field.
    expect((input.element as HTMLInputElement).value).toBe('plain-before')

    await input.setValue('sk-custom-999')
    await wrapper.find('[data-testid="btn-toggle-custom-reveal-1"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="custom-secret-input-1"]').attributes('type')).toBe('text')
    await wrapper.find('[data-testid="btn-toggle-custom-reveal-1"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="custom-secret-input-1"]').attributes('type')).toBe('password')

    // Cancel drops the draft, so an empty sensitive custom row never reaches the fork body.
    await wrapper.find('[data-testid="btn-cancel-custom-secret-1"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="custom-secret-input-1"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="custom-masked-secret-1"]').text()).toBe('••••••••••••')
    expect(wrapper.text()).toContain('未设置 · 只写保护')

    await wrapper.find('[data-testid="fork-run"]').trigger('click')
    await flushPromises()
    expect(forkBody).not.toBeNull()
    expect(Object.prototype.hasOwnProperty.call(forkBody, 'new_custom')).toBe(false)
    expect(JSON.stringify(forkBody)).not.toContain('sk-custom-999')
    expect(JSON.stringify(forkBody)).not.toContain('plain-before')
    expect(wrapper.html()).not.toContain('sk-custom-999')

    // Re-entering the secret needs an explicit unlock, which then shows the password field again.
    await wrapper.find('[data-testid="btn-edit-custom-secret-1"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="custom-secret-input-1"]').attributes('type')).toBe('password')
    expect((wrapper.find('[data-testid="custom-secret-input-1"]').element as HTMLInputElement).value).toBe('')

    wrapper.unmount()
  })

  it('submits a sensitive custom draft once and burns it after a successful save', async () => {
    installFetch((url, init) => {
      if (url === '/api/v1/runs/run-1/vars') return jsonOk(varsResponse([]))
      if (url === '/api/v1/vars' && init?.method === 'PUT') return jsonOk({ updated: [] })
      throw new Error(`unexpected ${url}`)
    })

    const wrapper = mount(RunSideDrawer, {
      props: { runId: 'run-1', namespace: 'default', initialTab: 'vars', initialExpanded: true }
    })
    await flushPromises()

    await wrapper.find('[data-testid="add-custom-var"]').trigger('click')
    await flushPromises()
    await wrapper.find('[data-testid="custom-var-name-1"]').setValue('custom_secret')
    await wrapper.find('[data-testid="custom-var-sensitive-1"]').setValue(true)
    await flushPromises()
    await wrapper.find('[data-testid="custom-secret-input-1"]').setValue('sk-custom-999')
    await flushPromises()

    expect(wrapper.find('[data-testid="custom-masked-secret-1"]').exists()).toBe(false)

    await wrapper.find('[data-testid="save-vars"]').trigger('click')
    await flushPromises()

    const put = calls.find((c) => c.url === '/api/v1/vars' && c.method === 'PUT')!
    expect(put).toBeDefined()
    expect(JSON.parse(put.body!).entries).toEqual([
      { name: 'custom_secret', value: 'sk-custom-999', sensitive: true }
    ])
    expect(wrapper.html()).not.toContain('sk-custom-999')
    expect(wrapper.find('[data-testid="custom-secret-input-1"]').exists()).toBe(false)

    wrapper.unmount()
  })

  it('collapses on a narrow viewport and expands into the full-screen overlay', async () => {
    installFetch((url) => {
      if (url === '/api/v1/runs/run-1/vars') return jsonOk(varsResponse([variable()]))
      throw new Error(`unexpected ${url}`)
    })

    const wrapper = mount(RunSideDrawer, {
      props: { runId: 'run-1', namespace: 'default', narrow: true }
    })
    await flushPromises()

    const root = wrapper.find('[data-testid="run-side-drawer"]')
    expect(root.classes()).toContain('is-collapsed')
    expect(root.classes()).not.toContain('is-overlay')
    expect(calls).toHaveLength(0)

    await wrapper.find('[data-testid="side-drawer-collapse"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="run-side-drawer"]').classes()).toContain('is-overlay')
    expect(wrapper.find('[data-testid="side-drawer-close"]').text()).toContain('← 返回画布')
    // Still no vars request: the overlay opened on the default Run Outputs tab.
    expect(calls).toHaveLength(0)

    await wrapper.find('[data-testid="side-drawer-close"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="run-side-drawer"]').classes()).toContain('is-collapsed')

    wrapper.unmount()
  })

  it('masks the JSON preview and forks with 422 retry then sensitive-free 201 navigation', async () => {
    let forkFails = true
    let forkBodies: Array<Record<string, unknown>> = []
    installFetch((url, init) => {
      if (url === '/api/v1/runs/run-1/vars') {
        return jsonOk(
          varsResponse([
            variable({ name: 'parallelism', kind: 'number', type_expr: 'number', value: 1 }),
            variable({ name: 'work_api_key', kind: 'string', sensitive: true, is_set: true, value: undefined })
          ])
        )
      }
      if (url === '/api/v1/runs/run-1/fork' && init?.method === 'POST') {
        forkBodies.push(JSON.parse(String(init.body)) as Record<string, unknown>)
        if (forkFails) {
          return jsonFail(422, { error: 'parallelism must be >= 1' })
        }
        return jsonOk(
          { run_id: 'run-forked-2', namespace: 'default', status: 'PENDING', plan_sha256: 'sha' },
          201
        )
      }
      throw new Error(`unexpected ${url}`)
    })

    const wrapper = mount(RunSideDrawer, {
      props: { runId: 'run-1', namespace: 'default', initialTab: 'vars', initialExpanded: true }
    })
    await flushPromises()

    await wrapper.find('[data-testid="preview-vars-json"]').trigger('click')
    await flushPromises()
    const preview = wrapper.find('[data-testid="masked-vars-preview"]')
    expect(preview.exists()).toBe(true)
    expect(preview.text()).toContain('"work_api_key": "<sensitive>"')

    await wrapper.find('[data-testid="fork-run"]').trigger('click')
    await flushPromises()
    const banner = wrapper.find('[data-testid="vars-error-banner"]')
    expect(banner.exists()).toBe(true)
    expect(banner.text()).toContain('parallelism must be >= 1')
    const parallelismInput = wrapper.find('[data-testid="var-input-number-parallelism"]')
    expect((parallelismInput.element as HTMLInputElement).value).toBe('1')

    await parallelismInput.setValue('8')
    forkFails = false
    await wrapper.find('[data-testid="fork-run"]').trigger('click')
    await flushPromises()

    expect(forkBodies).toHaveLength(2)
    expect(forkBodies[1]).toEqual({
      namespace: 'default',
      persist_scope: 'none',
      vars: { parallelism: 8 }
    })
    expect(JSON.stringify(forkBodies[1])).not.toContain('work_api_key')
    expect(window.location.pathname).toBe('/runs/run-forked-2')

    wrapper.unmount()
  })
})
