import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import type { LogEvent } from '../api/types'
import { buildLogLines, formatLogPrefix } from '../lib/logStream'
import { logEventFromWSEvent } from '../lib/liveLog'
import NodeInspectorDrawer from '../components/NodeInspectorDrawer.vue'

const apiMocks = vi.hoisted(() => ({
  getNode: vi.fn(),
  getNodeLogs: vi.fn(),
  postDiaryMessage: vi.fn(),
  rerunNode: vi.fn(),
  mintPreviewUrl: vi.fn()
}))

vi.mock('../api/client', () => apiMocks)

let seq = 0
function mk(partial: Partial<LogEvent>): LogEvent {
  seq += 1
  return {
    timestamp: `2026-11-30T10:00:${String(seq % 60).padStart(2, '0')}Z`,
    run_id: 'run-1',
    node_addr: 'worker.a',
    epoch: 3,
    process_id: 'proc-1',
    kind: 'assistant_message_delta',
    ...partial
  }
}

describe('buildLogLines prefix contract', () => {
  it('renders role and round when present', () => {
    expect(formatLogPrefix(3, 'worker', 2, 'assistant_message_delta')).toBe(
      '[e3 · worker#2 · assistant_message_delta]'
    )
  })

  it('omits the round when the role has no positive round', () => {
    expect(formatLogPrefix(3, 'qc', 0, 'assistant_message_delta')).toBe(
      '[e3 · qc · assistant_message_delta]'
    )
  })

  it('degrades legacy untagged events to the epoch/kind prefix', () => {
    expect(formatLogPrefix(3, undefined, undefined, 'assistant_message')).toBe(
      '[e3 · assistant_message]'
    )
    const lines = buildLogLines([mk({ kind: 'assistant_message', text: 'legacy' })])
    expect(lines).toHaveLength(1)
    expect(lines[0].prefix).toBe('[e3 · assistant_message]')
    expect(lines[0].text).toBe('legacy')
  })
})

describe('buildLogLines coalescing contract', () => {
  it('coalesces contiguous deltas that share a stream key', () => {
    const lines = buildLogLines([
      mk({ text: 'Hel', session_role: 'worker', round: 1, tool_call_id: 'tc-1' }),
      mk({ text: 'lo', session_role: 'worker', round: 1, tool_call_id: 'tc-1' }),
      mk({ text: '!', session_role: 'worker', round: 1, tool_call_id: 'tc-1' })
    ])
    expect(lines).toHaveLength(1)
    expect(lines[0].text).toBe('Hello!')
  })

  it('starts a new line when the stream key changes', () => {
    const lines = buildLogLines([
      mk({ text: 'first', session_role: 'worker', round: 1, tool_call_id: 'tc-1' }),
      mk({ text: 'second', session_role: 'worker', round: 1, tool_call_id: 'tc-2' })
    ])
    expect(lines).toHaveLength(2)
    expect(lines.map((l) => l.text)).toEqual(['first', 'second'])
  })

  it('splits a chunk on newlines', () => {
    const lines = buildLogLines([
      mk({ text: 'line1\nline2', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['line1', 'line2'])
  })

  it('flushes the open line when the kind changes', () => {
    const lines = buildLogLines([
      mk({ text: 'reasoning', kind: 'assistant_reasoning_delta', session_role: 'worker', round: 1 }),
      mk({ text: 'shell out', kind: 'tool_shell_output', session_role: 'worker', round: 1 }),
      mk({ text: 'more reasoning', kind: 'assistant_reasoning_delta', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['reasoning', 'shell out', 'more reasoning'])
  })
})

describe('buildLogLines snapshot reconciliation', () => {
  it('drops an exact duplicate trailing snapshot', () => {
    const lines = buildLogLines([
      mk({ text: 'Hello ', session_role: 'worker', round: 1 }),
      mk({ text: 'world', session_role: 'worker', round: 1 }),
      mk({ text: 'Hello world', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines).toHaveLength(1)
    expect(lines[0].text).toBe('Hello world')
  })

  it('emits only the suffix when the snapshot extends the buffer', () => {
    const lines = buildLogLines([
      mk({ text: 'Hello ', session_role: 'worker', round: 1 }),
      mk({ text: 'Hello world!', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines).toHaveLength(1)
    expect(lines[0].text).toBe('Hello world!')
  })

  it('drops the snapshot when the buffer already extends it', () => {
    const lines = buildLogLines([
      mk({ text: 'Hello world', session_role: 'worker', round: 1 }),
      mk({ text: 'Hello', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['Hello world'])
  })

  it('emits the full snapshot once when it diverges from the buffer', () => {
    const lines = buildLogLines([
      mk({ text: 'draft', session_role: 'worker', round: 1 }),
      mk({ text: 'final text', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['draft', 'final text'])
  })

  it('does not reopen a delta line closed by an intervening event', () => {
    const lines = buildLogLines([
      mk({ text: 'start ', session_role: 'worker', round: 1 }),
      mk({ text: 'tool out', kind: 'tool_shell_output', session_role: 'worker', round: 1, tool_call_id: 'tc-9' }),
      mk({ text: 'start more', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['start ', 'tool out', 'more'])
    expect(lines[0].text).toBe('start ')
  })

  it('starts a snapshot suffix on a new line when the delta ended with a newline', () => {
    const lines = buildLogLines([
      mk({ text: 'one\n', session_role: 'worker', round: 1 }),
      mk({ text: 'one\ntwo', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['one', 'two'])
  })

  it('keeps a later message snapshot that repeats an earlier paragraph when new deltas diverge', () => {
    const lines = buildLogLines([
      mk({ text: 'para', session_role: 'worker', round: 1 }),
      mk({ text: 'para', kind: 'assistant_message', session_role: 'worker', round: 1 }),
      mk({ text: 'different', session_role: 'worker', round: 1 }),
      mk({ text: 'para', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['para', 'different', 'para'])
  })

  it('an empty message snapshot still closes the buffer so later chunks start a new paragraph', () => {
    const lines = buildLogLines([
      mk({ text: 'first', session_role: 'worker', round: 1 }),
      mk({ kind: 'assistant_message', text: '', session_role: 'worker', round: 1 }),
      mk({ text: 'second', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['first', 'second'])
  })

  it('an empty reasoning snapshot still closes the reasoning buffer', () => {
    const lines = buildLogLines([
      mk({ kind: 'assistant_reasoning_delta', text: 'think', session_role: 'worker', round: 1 }),
      mk({ kind: 'assistant_reasoning', text: '', session_role: 'worker', round: 1 }),
      mk({ kind: 'assistant_reasoning_delta', text: 'again', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['think', 'again'])
  })

  it('never prints the same paragraph twice across repeated snapshots', () => {
    const lines = buildLogLines([
      mk({ text: 'para', session_role: 'worker', round: 1 }),
      mk({ text: 'para', kind: 'assistant_message', session_role: 'worker', round: 1 }),
      mk({ text: 'para', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines).toHaveLength(1)
    expect(lines[0].text).toBe('para')
  })

  it('splits a multi-line extending snapshot suffix into separate line records', () => {
    const lines = buildLogLines([
      mk({ text: 'para', session_role: 'worker', round: 1 }),
      mk({ text: 'para\nsecond\nthird', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['para', 'second', 'third'])
  })

  it('keeps the first snapshot suffix segment on the open line and splits the rest', () => {
    const lines = buildLogLines([
      mk({ text: 'para', session_role: 'worker', round: 1 }),
      mk({ text: 'para and more\nsecond', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['para and more', 'second'])
  })

  it('splits a multi-line snapshot suffix that follows a newline-terminated delta', () => {
    const lines = buildLogLines([
      mk({ text: 'one\n', session_role: 'worker', round: 1 }),
      mk({ text: 'one\ntwo\nthree', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['one', 'two', 'three'])
  })

  it('splits a multi-line suffix when the delta line was already closed', () => {
    const lines = buildLogLines([
      mk({ text: 'start ', session_role: 'worker', round: 1 }),
      mk({ text: 'tool out', kind: 'tool_shell_output', session_role: 'worker', round: 1, tool_call_id: 'tc-9' }),
      mk({ text: 'start more\nextra', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['start ', 'tool out', 'more', 'extra'])
  })

  it('splits a multi-line diverged snapshot into separate line records', () => {
    const lines = buildLogLines([
      mk({ text: 'draft', session_role: 'worker', round: 1 }),
      mk({ text: 'first\nsecond', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['draft', 'first', 'second'])
  })

  it('splits multi-line reasoning snapshot suffixes', () => {
    const lines = buildLogLines([
      mk({ kind: 'assistant_reasoning_delta', text: 'think', session_role: 'worker', round: 1 }),
      mk({ kind: 'assistant_reasoning', text: 'think\nharder', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['think', 'harder'])
  })

  it('preserves chronological order when a snapshot interrupts another open stream', () => {
    const lines = buildLogLines([
      mk({ kind: 'tool_shell_output', text: 'A', session_role: 'worker', round: 1, tool_call_id: 'tc-1' }),
      mk({ kind: 'assistant_message', text: 'B', session_role: 'worker', round: 1 }),
      mk({ kind: 'tool_shell_output', text: 'C', session_role: 'worker', round: 1, tool_call_id: 'tc-1' })
    ])
    expect(lines.map((l) => l.text)).toEqual(['A', 'B', 'C'])
  })

  it('splits multiline generic events into separate line records', () => {
    const lines = buildLogLines([
      mk({ kind: 'gatekeeper_failure', text: 'check failed\nexit code 1', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['check failed', 'exit code 1'])
    for (const line of lines) {
      expect(line.text).not.toContain('\n')
    }
  })

  it('never embeds a newline inside a rendered line', () => {
    const lines = buildLogLines([
      mk({ text: 'a\n', session_role: 'worker', round: 1 }),
      mk({ text: 'a\nb', kind: 'assistant_message', session_role: 'worker', round: 1 }),
      mk({ text: 'b\nc\nd', session_role: 'worker', round: 1 }),
      mk({ text: 'x\ny', kind: 'assistant_message', session_role: 'qc', round: 1 }),
      mk({ text: 'shell 1\nshell 2', kind: 'tool_shell_output', session_role: 'worker', round: 1, tool_call_id: 'tc-1' })
    ])
    expect(lines.length).toBeGreaterThan(0)
    for (const line of lines) {
      expect(line.text).not.toContain('\n')
    }
  })
})

describe('buildLogLines housekeeping suppression', () => {
  it('skips blank usage rows and empty snapshots', () => {
    const lines = buildLogLines([
      mk({ kind: 'assistant_usage', text: undefined }),
      mk({ kind: 'assistant_message', text: '' }),
      mk({ kind: 'assistant_reasoning', text: '' }),
      mk({ text: '', kind: 'assistant_reasoning_delta' }),
      mk({ text: 'visible', kind: 'assistant_message', session_role: 'worker', round: 1 })
    ])
    expect(lines.map((l) => l.text)).toEqual(['visible'])
  })
})

describe('NodeInspectorDrawer session-attributed log rendering', () => {
  beforeEach(() => {
    seq = 0
    apiMocks.getNode.mockReset()
    apiMocks.getNodeLogs.mockReset()
    apiMocks.postDiaryMessage.mockReset()
    apiMocks.rerunNode.mockReset()
    apiMocks.getNode.mockResolvedValue({
      run_id: 'run-1',
      node_addr: 'worker.a',
      current_epoch: 3,
      status: 'RUNNING',
      manual_paused: false,
      checkpoints: [],
      artifacts: []
    })
  })

  it('renders worker and QC prefix badges and coalesced text', async () => {
    apiMocks.getNodeLogs.mockResolvedValue([
      mk({ text: 'Hello ', session_role: 'worker', round: 1 }),
      mk({ text: 'world', session_role: 'worker', round: 1 })
    ])

    const wrapper = mount(NodeInspectorDrawer, {
      props: {
        runId: 'run-1',
        nodeAddr: 'worker.a',
        liveLogs: [mk({ kind: 'assistant_reasoning_delta', text: 'thinking', session_role: 'qc', round: 1 })]
      }
    })
    await flushPromises()

    const text = wrapper.text()
    expect(text).toContain('[e3 · worker#1 · assistant_message_delta]')
    expect(text).toContain('[e3 · qc#1 · assistant_reasoning_delta]')
    expect(text).toContain('Hello world')
    expect(text).toContain('thinking')
  })

  it('dedupes live events that were already archived by event_id', async () => {
    const historical = mk({ event_id: 'ev-1', text: 'once', session_role: 'worker', round: 1 })
    const live = mk({ event_id: 'ev-1', text: 'once', session_role: 'worker', round: 1 })
    apiMocks.getNodeLogs.mockResolvedValue([historical])

    const wrapper = mount(NodeInspectorDrawer, {
      props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [live] }
    })
    await flushPromises()

    expect(wrapper.findAll('.log-line')).toHaveLength(1)
    expect(wrapper.text()).toContain('once')
  })

  it('pauses auto-scroll when scrolled up and resumes within 24px of the bottom', async () => {
    apiMocks.getNodeLogs.mockResolvedValue([
      mk({ text: 'seed', session_role: 'worker', round: 1 })
    ])

    const wrapper = mount(NodeInspectorDrawer, {
      props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
    })
    await flushPromises()

    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { configurable: true, value: 500 })
    Object.defineProperty(viewer, 'clientHeight', { configurable: true, value: 200 })
    Object.defineProperty(viewer, 'scrollTop', { configurable: true, writable: true, value: 100 })

    // Far from the bottom: pause following.
    viewer.dispatchEvent(new Event('scroll'))
    await wrapper.setProps({
      liveLogs: [mk({ kind: 'assistant_reasoning_delta', text: 'paused', session_role: 'qc', round: 1 })]
    })
    await flushPromises()
    expect(viewer.scrollTop).toBe(100)

    // Back within 24px: resume following.
    viewer.scrollTop = 280
    viewer.dispatchEvent(new Event('scroll'))
    await wrapper.setProps({
      liveLogs: [
        mk({ kind: 'assistant_reasoning_delta', text: 'paused', session_role: 'qc', round: 1 }),
        mk({ text: 'resumed', session_role: 'worker', round: 2 })
      ]
    })
    await flushPromises()
    expect(viewer.scrollTop).toBe(500)
  })
})
describe('RunDetailView sofa-events metadata mapping', () => {
  it('maps every session attribution field from a live sofa-events payload', () => {
    const mapped = logEventFromWSEvent(
      {
        topic: 'sofa-events',
        type: 'assistant_message_delta',
        run_id: 'run-9',
        node_addr: 'worker.a',
        epoch: 4,
        timestamp: '2026-11-30T10:00:00Z',
        payload: {
          timestamp: '2026-11-30T10:00:01Z',
          run_id: 'run-9',
          node_addr: 'worker.a',
          epoch: 4,
          process_id: 'proc-9',
          event_id: 'ev-9',
          kind: 'assistant_message_delta',
          text: 'chunk',
          tool_call_id: 'tc-9',
          tool_name: 'shell',
          session_role: 'qc',
          round: 2,
          session_id: 'sess-9',
          model: 'gpt-5',
          usage: { input_tokens: 11, output_tokens: 4, reasoning_tokens: 2, cache_read_tokens: 1 }
        }
      },
      'run-fallback'
    )
    expect(mapped).not.toBeNull()
    expect(mapped).toMatchObject({
      run_id: 'run-9',
      node_addr: 'worker.a',
      epoch: 4,
      event_id: 'ev-9',
      kind: 'assistant_message_delta',
      text: 'chunk',
      tool_call_id: 'tc-9',
      tool_name: 'shell',
      session_role: 'qc',
      round: 2,
      session_id: 'sess-9',
      model: 'gpt-5'
    })
    expect(mapped!.usage).toEqual({
      input_tokens: 11,
      output_tokens: 4,
      reasoning_tokens: 2,
      cache_read_tokens: 1
    })
  })

  it('falls back to the event envelope and returns null without a node address', () => {
    const mapped = logEventFromWSEvent(
      {
        topic: 'sofa-events',
        type: 'assistant_text',
        run_id: 'run-env',
        node_addr: 'worker.env',
        epoch: 5,
        timestamp: '2026-11-30T10:00:00Z',
        payload: { text: 'env line' }
      },
      'run-fallback'
    )
    expect(mapped).not.toBeNull()
    expect(mapped!.run_id).toBe('run-env')
    expect(mapped!.node_addr).toBe('worker.env')
    expect(mapped!.epoch).toBe(5)
    expect(mapped!.kind).toBe('assistant_text')
    expect(mapped!.text).toBe('env line')
    expect(mapped!.session_role).toBeUndefined()
    expect(mapped!.round).toBeUndefined()

    expect(
      logEventFromWSEvent(
        {
          topic: 'sofa-events',
          timestamp: '2026-11-30T10:00:00Z',
          payload: {}
        },
        'run-fallback'
      )
    ).toBeNull()
  })
})
