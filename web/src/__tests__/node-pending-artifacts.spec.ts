import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import type { DecisionCard, NodeDetailResponse, PublishedArtifact } from '../api/types'
import NodeInspectorDrawer from '../components/NodeInspectorDrawer.vue'
import App from '../App.vue'

const apiMocks = vi.hoisted(() => ({
  getNode: vi.fn(),
  getNodeLogs: vi.fn(),
  postDiaryMessage: vi.fn(),
  rerunNode: vi.fn(),
  mintPreviewUrl: vi.fn(),
  apiRequest: vi.fn(),
  listDecisions: vi.fn(),
  respondDecision: vi.fn(),
  listRuns: vi.fn(),
  getRun: vi.fn(),
  pauseRun: vi.fn(),
  resumeRun: vi.fn(),
  deleteRun: vi.fn(),
  connectWS: vi.fn(() => ({ close: vi.fn() })),
  getApiToken: vi.fn(() => ''),
  setApiToken: vi.fn(),
  clearApiToken: vi.fn()
}))

vi.mock('../api/client', () => apiMocks)

function artifact(partial: Partial<PublishedArtifact> & { id: string }): PublishedArtifact {
  return {
    name: 'file.txt',
    type: 'file',
    rel_path: 'file.txt',
    container_path: '/workspace/file.txt',
    blob_key: partial.id,
    sha256: 'sha',
    size_bytes: 10,
    ...partial
  }
}

function nodeDetail(partial: Partial<NodeDetailResponse> = {}): NodeDetailResponse {
  return {
    run_id: 'run-1',
    node_addr: 'worker.impl',
    current_epoch: 2,
    status: 'WAITING_HUMAN',
    manual_paused: false,
    checkpoints: [],
    artifacts: [],
    ...partial
  }
}

function approvalCard(partial: Partial<DecisionCard> = {}): DecisionCard {
  return {
    card_id: 'dec-1',
    run_id: 'run-1',
    node_addr: 'worker.impl',
    epoch: 2,
    kind: 'human_approval',
    status: 'PENDING',
    commit_sha: 'deadbeef1234567890abcdef1234567890abcdef',
    artifact_ids: ['art-1'],
    created_at: '2026-11-30T10:00:00Z',
    updated_at: '2026-11-30T10:00:00Z',
    ...partial
  }
}

function textResponse(body: string) {
  return {
    ok: true,
    status: 200,
    text: async () => body,
    json: async () => JSON.parse(body)
  }
}

function resetMocks() {
  for (const mock of Object.values(apiMocks)) {
    if (typeof (mock as { mockReset?: () => void }).mockReset === 'function') {
      ;(mock as unknown as { mockReset: () => void }).mockReset()
    }
  }
  apiMocks.connectWS.mockImplementation(() => ({ close: vi.fn() }))
  apiMocks.getApiToken.mockReturnValue('')
  apiMocks.getNodeLogs.mockResolvedValue([])
  apiMocks.listDecisions.mockResolvedValue([])
  apiMocks.listRuns.mockResolvedValue([])
  apiMocks.apiRequest.mockResolvedValue(textResponse(''))
}

function mountDrawer() {
  return mount(NodeInspectorDrawer, {
    props: { runId: 'run-1', nodeAddr: 'worker.impl', liveLogs: [] }
  })
}

describe('NodeInspectorDrawer pending approval artifacts', () => {
  beforeEach(resetMocks)
  afterEach(() => vi.restoreAllMocks())

  it('renders pending artifacts badged Pending Approval when published artifacts are empty', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        artifacts: [],
        pending_publication: {
          commit_sha: 'abc123',
          artifact_ids: ['art-pending-1'],
          artifacts: [artifact({ id: 'art-pending-1', name: 'summary.md', rel_path: 'summary.md' })]
        }
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    const badges = wrapper.findAll('[data-testid="pending-approval-badge"]')
    expect(badges).toHaveLength(1)
    expect(badges[0].text()).toContain('Pending Approval')
    expect(wrapper.text()).toContain('Pending Approval Artifacts')
    expect(wrapper.text()).toContain('summary.md')
    expect(wrapper.text()).toContain('awaiting approval')
  })

  it('renders pending artifacts alongside published artifacts when both exist', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        artifacts: [artifact({ id: 'art-published-1', name: 'report.txt', rel_path: 'report.txt' })],
        pending_publication: {
          commit_sha: 'abc123',
          artifact_ids: ['art-pending-1'],
          artifacts: [artifact({ id: 'art-pending-1', name: 'summary.md', rel_path: 'summary.md' })]
        }
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    expect(wrapper.text()).toContain('report.txt')
    expect(wrapper.text()).toContain('summary.md')
    expect(wrapper.findAll('[data-testid="pending-approval-badge"]')).toHaveLength(1)
  })
})

describe('NodeInspectorDrawer inline node approval', () => {
  beforeEach(resetMocks)
  afterEach(() => vi.restoreAllMocks())

  it('renders the pending human_approval card for the selected node and approves inline', async () => {
    const detail = nodeDetail()
    apiMocks.getNode.mockResolvedValue(detail)
    apiMocks.listDecisions.mockResolvedValue([approvalCard()])
    apiMocks.respondDecision.mockResolvedValue(undefined)

    const wrapper = mountDrawer()
    await flushPromises()

    expect(apiMocks.listDecisions).toHaveBeenCalledWith({ run_id: 'run-1', status: 'PENDING' })
    expect(wrapper.find('[data-decision-id="dec-1"]').exists()).toBe(true)
    expect(apiMocks.getNode).toHaveBeenCalledTimes(1)

    const approve = wrapper.find('[data-testid="approve-dec-1"]')
    expect(approve.exists()).toBe(true)
    await approve.trigger('click')
    await flushPromises()

    expect(apiMocks.respondDecision).toHaveBeenCalledWith('dec-1', {
      run_id: 'run-1',
      node_addr: 'worker.impl',
      approved: true,
      commit_sha: 'deadbeef1234567890abcdef1234567890abcdef',
      artifact_ids: ['art-1'],
      answer_text: ''
    })
    expect(apiMocks.getNode).toHaveBeenCalledTimes(2)
    expect(wrapper.emitted('mutated')).toBeTruthy()
  })

  it('ignores pending cards that belong to other nodes', async () => {
    apiMocks.getNode.mockResolvedValue(nodeDetail())
    apiMocks.listDecisions.mockResolvedValue([
      approvalCard({ card_id: 'dec-other', node_addr: 'worker.other' })
    ])

    const wrapper = mountDrawer()
    await flushPromises()

    expect(wrapper.find('[data-decision-id="dec-other"]').exists()).toBe(false)
  })
})

describe('ArtifactTextPreview safe non-HTML rendering', () => {
  beforeEach(resetMocks)
  afterEach(() => vi.restoreAllMocks())

  const ticketedUrl = '/api/v1/runs/run-1/artifacts/art-md-1/content?ticket=tkt-md'

  it('renders fetched markdown as escaped text with a download link and no script element', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        artifacts: [artifact({ id: 'art-md-1', name: 'summary.md', rel_path: 'summary.md' })]
      })
    )
    apiMocks.mintPreviewUrl.mockResolvedValue(ticketedUrl)
    apiMocks.apiRequest.mockResolvedValue(
      textResponse('# Report\n<script>alert(1)</script>\nall good')
    )

    const wrapper = mountDrawer()
    await flushPromises()

    const previewButton = wrapper
      .findAll('button')
      .find((b) => b.text().includes('Preview summary.md'))
    expect(previewButton).toBeTruthy()
    await previewButton!.trigger('click')
    await flushPromises()

    expect(apiMocks.mintPreviewUrl).toHaveBeenCalledWith('run-1', 'art-md-1')
    expect(apiMocks.apiRequest).toHaveBeenCalledWith(ticketedUrl)

    const pre = wrapper.find('[data-testid="artifact-text-preview"] pre')
    expect(pre.exists()).toBe(true)
    expect(pre.text()).toContain('<script>alert(1)</script>')
    expect(wrapper.findAll('script')).toHaveLength(0)
    expect(pre.element.querySelector('script')).toBeNull()

    const download = wrapper.find('[data-testid="artifact-download"]')
    expect(download.exists()).toBe(true)
    expect(download.attributes('href')).toBe(ticketedUrl)
    expect(download.attributes('download')).not.toBeUndefined()

    const openLink = wrapper.find('[data-testid="artifact-open"]')
    expect(openLink.attributes('href')).toBe(ticketedUrl)
    expect(openLink.attributes('target')).toBe('_blank')
    expect(openLink.attributes('rel')).toBe('noopener noreferrer')
  })

  it('truncates oversized preview content and says so', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        artifacts: [artifact({ id: 'art-md-1', name: 'summary.md', rel_path: 'summary.md' })]
      })
    )
    apiMocks.mintPreviewUrl.mockResolvedValue(ticketedUrl)
    apiMocks.apiRequest.mockResolvedValue(textResponse('x'.repeat(300_000)))

    const wrapper = mountDrawer()
    await flushPromises()

    const previewButton = wrapper
      .findAll('button')
      .find((b) => b.text().includes('Preview summary.md'))
    await previewButton!.trigger('click')
    await flushPromises()

    expect(wrapper.text().toLowerCase()).toContain('truncated')
    expect(wrapper.find('[data-testid="artifact-text-preview"] pre').text().length).toBeLessThanOrEqual(
      200 * 1024
    )
  })

  it('keeps download and open links available when the text fetch fails', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        artifacts: [artifact({ id: 'art-md-1', name: 'summary.md', rel_path: 'summary.md' })]
      })
    )
    apiMocks.mintPreviewUrl.mockResolvedValue(ticketedUrl)
    apiMocks.apiRequest.mockRejectedValue(new Error('boom'))

    const wrapper = mountDrawer()
    await flushPromises()

    const previewButton = wrapper
      .findAll('button')
      .find((b) => b.text().includes('Preview summary.md'))
    await previewButton!.trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('boom')
    expect(wrapper.find('[data-testid="artifact-download"]').attributes('href')).toBe(ticketedUrl)
    expect(wrapper.find('[data-testid="artifact-open"]').attributes('href')).toBe(ticketedUrl)
  })
})

describe('ArtifactSandboxPreview red-line preserved', () => {
  beforeEach(resetMocks)
  afterEach(() => vi.restoreAllMocks())

  it('routes HTML artifacts to the sandboxed iframe with exact attributes', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        artifacts: [
          artifact({ id: 'art-html-1', name: 'prototype.html', rel_path: 'prototype.html' })
        ]
      })
    )
    apiMocks.mintPreviewUrl.mockResolvedValue(
      '/api/v1/runs/run-1/artifacts/art-html-1/content?ticket=tkt-html'
    )

    const wrapper = mountDrawer()
    await flushPromises()

    const sandboxButton = wrapper
      .findAll('button')
      .find((b) => b.text().includes('Preview Sandbox HTML'))
    await sandboxButton!.trigger('click')
    await flushPromises()

    const iframe = wrapper.find('iframe')
    expect(iframe.exists()).toBe(true)
    expect(iframe.attributes('sandbox')).toBe('allow-scripts')
    expect(iframe.attributes('sandbox')).not.toContain('allow-same-origin')
    expect(iframe.attributes('sandbox')).not.toContain('allow-top-navigation')
    expect(iframe.attributes('sandbox')).not.toContain('allow-popups')
    expect(iframe.attributes('sandbox')).not.toContain('allow-forms')
    expect(iframe.attributes('referrerpolicy')).toBe('no-referrer')
    expect(iframe.attributes('src')).toBe(
      '/api/v1/runs/run-1/artifacts/art-html-1/content?ticket=tkt-html'
    )
    expect(wrapper.find('[data-testid="artifact-text-preview"]').exists()).toBe(false)
    expect(wrapper.findAll('script')).toHaveLength(0)
  })
})

describe('App top-bar pending decision badge', () => {
  beforeEach(resetMocks)
  afterEach(() => vi.restoreAllMocks())

  it('shows the pending decision count when greater than zero', async () => {
    apiMocks.listDecisions.mockResolvedValue([approvalCard(), approvalCard({ card_id: 'dec-2' })])

    const wrapper = mount(App)
    await flushPromises()

    const badge = wrapper.find('[data-testid="pending-decisions-badge"]')
    expect(badge.exists()).toBe(true)
    expect(badge.text()).toBe('2')
  })

  it('omits the badge when nothing is pending', async () => {
    apiMocks.listDecisions.mockResolvedValue([])

    const wrapper = mount(App)
    await flushPromises()

    expect(wrapper.find('[data-testid="pending-decisions-badge"]').exists()).toBe(false)
  })

  it('keeps navigation usable when the pending count fails to load', async () => {
    apiMocks.listDecisions.mockRejectedValue(new Error('decisions offline'))

    const wrapper = mount(App)
    await flushPromises()

    expect(wrapper.find('[data-testid="pending-decisions-badge"]').exists()).toBe(false)
    const decisionsNav = wrapper.findAll('button').find((b) => b.text().includes('Decisions'))
    expect(decisionsNav).toBeTruthy()
  })
})
