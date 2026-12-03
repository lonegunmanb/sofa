import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import DecisionsView from '../views/DecisionsView.vue'
import SettingsView from '../views/SettingsView.vue'
import { clearApiToken, getApiToken, setApiToken } from '../api/client'

describe('DecisionsView version-bound approvals, SettingsView write-only secrets, and sessionStorage auth', () => {
  const originalFetch = globalThis.fetch

  beforeEach(() => {
    window.sessionStorage.clear()
    window.localStorage.clear()
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
    vi.restoreAllMocks()
  })

  it('stores API token strictly in sessionStorage and never in localStorage', () => {
    setApiToken('tok-session-only')
    expect(getApiToken()).toBe('tok-session-only')
    expect(window.sessionStorage.getItem('sofa_api_token')).toBe('tok-session-only')
    expect(window.localStorage.length).toBe(0)

    clearApiToken()
    expect(getApiToken()).toBe('')
    expect(window.sessionStorage.getItem('sofa_api_token')).toBeNull()
  })

  it('renders a trap_human card and posts only the selected trap option', async () => {
    const pendingCards = [
      {
        card_id: 'dec-trap-9',
        run_id: 'run-9',
        node_addr: 'worker.impl',
        epoch: 3,
        kind: 'trap_human',
        status: 'PENDING',
        question: 'Ship this revision?',
        trap_type: 'human',
        trap_name: 'signoff',
        trap_options: [
          { id: 'approve', label: 'Approve' },
          { id: 'rework', label: 'Rework', require_feedback: true }
        ],
        created_at: '2026-11-27T10:00:00Z',
        updated_at: '2026-11-27T10:00:00Z'
      }
    ]

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      if (url.startsWith('/api/v1/decisions?status=PENDING')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({ decisions: pendingCards })
        } as Response
      }
      if (url === '/api/v1/decisions/dec-trap-9/respond' && init?.method === 'POST') {
        return {
          ok: true,
          status: 200,
          json: async () => ({ accepted: true, status: 'RUNNING', auto_resumed: true, epoch: 3 })
        } as Response
      }
      return { ok: true, status: 200, json: async () => ({ decisions: [] }) } as Response
    })
    globalThis.fetch = fetchMock as unknown as typeof fetch

    const wrapper = mount(DecisionsView)
    await flushPromises()

    expect(wrapper.text()).toContain('Ship this revision?')
    const reworkLabel = wrapper.find('[data-testid="trap-option-label-dec-trap-9-rework"]')
    expect(reworkLabel.exists()).toBe(true)
    expect(reworkLabel.text()).toContain('Rework')

    // A gated option must not submit without the required feedback.
    await wrapper.find('[data-testid="trap-option-dec-trap-9-rework"]').setValue()
    expect(
      wrapper.find('[data-testid="submit-decision-dec-trap-9"]').attributes('disabled')
    ).toBeDefined()

    await wrapper.find('[data-testid="feedback-dec-trap-9"]').setValue('needs another pass')
    await wrapper.find('[data-testid="submit-decision-dec-trap-9"]').trigger('click')
    await flushPromises()

    const postCall = fetchMock.mock.calls.find(
      ([u, i]) => String(u) === '/api/v1/decisions/dec-trap-9/respond' && i?.method === 'POST'
    )
    expect(postCall).toBeDefined()
    const payload = JSON.parse(String(postCall![1]!.body))
    expect(payload).toEqual({
      run_id: 'run-9',
      node_addr: 'worker.impl',
      selected_option: 'rework',
      answer_text: 'needs another pass'
    })
  })

  it('renders SettingsView secret input with type="password" and lists write-only secret metadata without plaintext', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, _init?: RequestInit) => {
      const url = String(input)
      if (url.startsWith('/api/v1/envs')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            scope: 'global',
            envs: [
              {
                name: 'LOG_LEVEL',
                value: 'info',
                scope: 'global',
                updated_at: '2026-11-27T08:00:00Z'
              }
            ]
          })
        } as Response
      }
      if (url.startsWith('/api/v1/secrets')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            scope: 'global',
            secrets: [
              {
                name: 'GITHUB_TOKEN',
                scope: 'global',
                updated_at: '2026-11-27T09:00:00Z'
              }
            ]
          })
        } as Response
      }
      return { ok: true, status: 200, json: async () => ({}) } as Response
    })
    globalThis.fetch = fetchMock as unknown as typeof fetch

    const wrapper = mount(SettingsView)
    await flushPromises()

    const secretInput = wrapper.find('[data-testid="secret-value-input"]')
    expect(secretInput.exists()).toBe(true)
    expect(secretInput.attributes('type')).toBe('password')

    const secretsTable = wrapper.find('[data-testid="secrets-table"]')
    expect(secretsTable.exists()).toBe(true)
    expect(secretsTable.text()).toContain('GITHUB_TOKEN')
    expect(secretsTable.text()).toContain('2026-11-27T09:00:00Z')
    expect(secretsTable.text()).toContain('write-only')

    // Store / Rotate secret sends PUT /api/v1/secrets without exposing value in table
    const nameInput = wrapper.find('input[placeholder="SECRET_NAME"]')
    await nameInput.setValue('API_KEY')
    await secretInput.setValue('super-secret-value')
    const secretForm = secretInput.element.closest('form')
    expect(secretForm).not.toBeNull()
    await wrapper.findAll('form')[1].trigger('submit')
    await flushPromises()

    const putSecretCall = fetchMock.mock.calls.find(
      ([u, i]) => String(u) === '/api/v1/secrets' && (i as RequestInit)?.method === 'PUT'
    )
    expect(putSecretCall).toBeDefined()
    expect(JSON.parse(String(putSecretCall![1]!.body))).toEqual({
      scope: 'global',
      name: 'API_KEY',
      value: 'super-secret-value'
    })
  })
})
