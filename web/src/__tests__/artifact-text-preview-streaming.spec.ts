import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

const apiMocks = vi.hoisted(() => ({
  mintPreviewUrl: vi.fn(),
  apiRequest: vi.fn()
}))

vi.mock('../api/client', () => apiMocks)

import ArtifactTextPreview from '../components/ArtifactTextPreview.vue'

const MAX_PREVIEW_BYTES = 200 * 1024
const CHUNK = 64 * 1024

/**
 * Reader double that records the exact call order so the spec can prove the body is abandoned at
 * the cap instead of being drained, and that `cancel()` is issued exactly once.
 */
class ReaderDouble {
  readonly order: string[] = []
  private index = 0
  private released = false

  constructor(private readonly chunks: Uint8Array[]) {}

  read = vi.fn(async () => {
    this.order.push('read')
    if (this.index >= this.chunks.length) return { done: true, value: undefined }
    const value = this.chunks[this.index]
    this.index += 1
    return { done: false, value }
  })

  cancel = vi.fn(async () => {
    this.order.push('cancel')
    this.released = true
    return undefined
  })

  releaseLock = vi.fn(() => {
    // Mimics the platform: a cancelled stream is already released.
    if (this.released) throw new TypeError('Cannot release a lock that is already released')
    this.released = true
  })
}

function streamOf(chunks: Uint8Array[]): { response: Response; reader: ReaderDouble } {
  const reader = new ReaderDouble(chunks)
  const response = {
    body: { getReader: () => reader },
    headers: { get: () => null },
    text: vi.fn(async () => '')
  } as unknown as Response
  return { response, reader }
}

function encode(text: string): Uint8Array {
  return new TextEncoder().encode(text)
}

function chunked(bytes: Uint8Array): Uint8Array[] {
  const chunks: Uint8Array[] = []
  for (let offset = 0; offset < bytes.length; offset += CHUNK) {
    chunks.push(bytes.subarray(offset, offset + CHUNK))
  }
  return chunks
}

beforeEach(() => {
  vi.clearAllMocks()
  apiMocks.mintPreviewUrl.mockResolvedValue('/preview/ticket')
})

describe('ArtifactTextPreview streaming cutoff', () => {
  it('abandons the body at 200 KiB without ever parsing truncated JSON', async () => {
    const payload = `{"big":"${'x'.repeat(300 * 1024)}","tail":"TAIL_MARKER"}`
    const bytes = encode(payload)
    expect(bytes.length).toBeGreaterThan(MAX_PREVIEW_BYTES)

    const { response, reader } = streamOf(chunked(bytes))
    apiMocks.apiRequest.mockResolvedValue(response)

    const realParse = JSON.parse.bind(JSON)
    const parseSpy = vi.spyOn(JSON, 'parse')
    const wrapper = mount(ArtifactTextPreview, {
      props: { runId: 'run-1', artifactId: 'art-1', title: 'huge.json' }
    })
    await flushPromises()

    // 64 KiB chunks fill the cap exactly on the fourth read; nothing is read afterwards.
    expect(reader.order).toEqual(['read', 'read', 'read', 'read', 'cancel'])
    expect(reader.cancel).toHaveBeenCalledTimes(1)
    expect(reader.releaseLock).toHaveBeenCalled()
    expect(wrapper.find('[data-testid="artifact-truncated"]').exists()).toBe(true)

    // The capped prefix is invalid JSON, so any implementation that parsed truncated content
    // (and swallowed the SyntaxError) is caught here: parse is never reached at all.
    expect(parseSpy).not.toHaveBeenCalled()
    for (const [value] of parseSpy.mock.calls) {
      if (typeof value !== 'string') continue
      expect(() => realParse(value)).not.toThrow()
    }

    const rendered = wrapper.find('pre.artifact-text').text()
    expect(rendered.length).toBe(MAX_PREVIEW_BYTES)
    expect(rendered.startsWith('{"big":"xxx')).toBe(true)
    // Plain text, not pretty-printed: a truncated document is never reformatted.
    expect(rendered).not.toContain('\n  "big"')
    expect(rendered).not.toContain('TAIL_MARKER')

    parseSpy.mockRestore()
    wrapper.unmount()
  })

  it('backs off a multi-byte character split by the byte cap', async () => {
    // The euro sign straddles the cap: its first byte is the last kept byte.
    const prefix = 'a'.repeat(MAX_PREVIEW_BYTES - 1)
    const bytes = encode(`${prefix}€€€${'z'.repeat(CHUNK)}`)
    expect(bytes.length).toBeGreaterThan(MAX_PREVIEW_BYTES)

    const { response, reader } = streamOf(chunked(bytes))
    apiMocks.apiRequest.mockResolvedValue(response)

    const wrapper = mount(ArtifactTextPreview, {
      props: { runId: 'run-1', artifactId: 'art-4', title: 'utf8.txt' }
    })
    await flushPromises()

    expect(reader.order).toEqual(['read', 'read', 'read', 'read', 'cancel'])
    expect(wrapper.find('[data-testid="artifact-truncated"]').exists()).toBe(true)

    const rendered = wrapper.find('pre.artifact-text').text()
    // The dangling first byte of the euro sign is dropped instead of surfacing as U+FFFD.
    expect(rendered).not.toContain('\uFFFD')
    expect(rendered.length).toBe(MAX_PREVIEW_BYTES - 1)
    expect(/^a+$/.test(rendered)).toBe(true)
    expect(new TextEncoder().encode(rendered).length).toBe(MAX_PREVIEW_BYTES - 1)
    wrapper.unmount()
  })

  it('pretty-prints a complete small JSON document', async () => {
    const { response, reader } = streamOf([encode('{"a":1,"b":[2]}')])
    apiMocks.apiRequest.mockResolvedValue(response)

    const wrapper = mount(ArtifactTextPreview, {
      props: { runId: 'run-1', artifactId: 'art-2', title: 'small.json' }
    })
    await flushPromises()

    expect(reader.order).toEqual(['read', 'read'])
    expect(reader.cancel).not.toHaveBeenCalled()
    expect(wrapper.find('[data-testid="artifact-truncated"]').exists()).toBe(false)
    expect(wrapper.find('pre.artifact-text').text()).toBe(
      JSON.stringify({ a: 1, b: [2] }, null, 2)
    )
    wrapper.unmount()
  })

  it('falls back to resp.text() when the streaming API is unavailable', async () => {
    const response = {
      body: null,
      headers: { get: () => null },
      text: vi.fn(async () => 'plain fallback')
    } as unknown as Response
    apiMocks.apiRequest.mockResolvedValue(response)

    const wrapper = mount(ArtifactTextPreview, {
      props: { runId: 'run-1', artifactId: 'art-3', title: 'notes.txt' }
    })
    await flushPromises()

    expect(response.text).toHaveBeenCalled()
    expect(wrapper.find('pre.artifact-text').text()).toBe('plain fallback')
    wrapper.unmount()
  })
})
