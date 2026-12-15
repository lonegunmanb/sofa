import { describe, expect, it, vi } from 'vitest'
import type { LogEvent } from '../api/types'
import { buildLogLines, createLogStreamAccumulator } from './logStream'

let seq = 0
function ev(partial: Partial<LogEvent>): LogEvent {
  seq += 1
  return {
    timestamp: `2026-12-04T10:00:${String(seq % 60).padStart(2, '0')}Z`,
    run_id: 'run-1',
    node_addr: 'worker.a',
    epoch: 2,
    process_id: 'proc-1',
    kind: 'system',
    ...partial
  }
}

function delta(text: string, extra: Partial<LogEvent> = {}): LogEvent {
  return ev({
    kind: 'assistant_message_delta',
    session_role: 'worker',
    session_id: 'sess-1',
    tool_call_id: 'call-1',
    text,
    ...extra
  })
}

describe('createLogStreamAccumulator incremental cursor', () => {
  it('only consumes events after the cursor', () => {
    const acc = createLogStreamAccumulator()
    const first = [ev({ text: 'boot' }), ev({ text: 'ready' })]
    acc.push(first)
    expect(acc.lines()).toHaveLength(2)

    acc.push([...first, ev({ text: 'third' })])
    expect(acc.lines()).toHaveLength(3)
    expect(acc.lines().map((l) => l.text)).toEqual(['boot', 'ready', 'third'])

    // Re-pushing the identical array must consume nothing new.
    acc.push([...first, ev({ text: 'third' })])
    expect(acc.lines()).toHaveLength(3)
  })

  it('keeps the baseline objects untouched when 100 delta frames arrive', () => {
    const acc = createLogStreamAccumulator()
    const baseline = [ev({ text: 'bootstrap' }), ev({ text: 'session open' })]
    acc.push(baseline)
    const emitted = acc.lines()
    expect(emitted).toHaveLength(2)
    const baselineRefs = emitted.slice()

    let source: LogEvent[] = baseline.slice()
    for (let i = 0; i < 100; i += 1) {
      source = [...source, delta(`c${i};`)]
      const out = acc.push(source)
      // The array identity never changes: no full re-projection of the history.
      expect(out).toBe(emitted)
    }

    const lines = acc.lines()
    expect(lines).toHaveLength(3)
    expect(lines[0]).toBe(baselineRefs[0])
    expect(lines[1]).toBe(baselineRefs[1])
    expect(lines[2].text).toBe(Array.from({ length: 100 }, (_, i) => `c${i};`).join(''))
    // Only the tail object was replaced while streaming.
    expect(lines[2]).not.toBe(baselineRefs[2])
  })

  it('buffers an unclosed line and starts a new line when the stream key changes', () => {
    const acc = createLogStreamAccumulator()
    acc.push([delta('Hel'), delta('lo')])
    expect(acc.lines()).toHaveLength(1)
    expect(acc.lines()[0].text).toBe('Hello')

    acc.push([delta('Hel'), delta('lo'), delta('!', { tool_call_id: 'call-2' })])
    expect(acc.lines().map((l) => l.text)).toEqual(['Hello', '!'])
  })

  it('bounds the materialized history at maxLines while keeping keys unique', () => {
    const acc = createLogStreamAccumulator({ maxLines: 3 })
    const events = Array.from({ length: 10 }, (_, i) => ev({ text: `line-${i}` }))
    acc.push(events)

    const lines = acc.lines()
    expect(lines).toHaveLength(3)
    expect(lines.map((l) => l.text)).toEqual(['line-7', 'line-8', 'line-9'])
    expect(new Set(lines.map((l) => l.key)).size).toBe(3)
  })

  it('drops the oldest lines for a single long-running stream without breaking the open line', () => {
    const acc = createLogStreamAccumulator({ maxLines: 2 })
    acc.push([delta('a'), delta('b'), delta('c')])
    expect(acc.lines()).toHaveLength(1)
    expect(acc.lines()[0].text).toBe('abc')

    acc.push([delta('a'), delta('b'), delta('c'), ev({ text: 'done' })])
    expect(acc.lines().map((l) => l.text)).toEqual(['abc', 'done'])
  })

  it('materializes the next contiguous chunk after truncation dropped earlier lines', () => {
    // The open delta record is always the newest line: any intervening non-delta event clears
    // `state.open`, so truncation can only drop closed lines. This pins that invariant so a
    // later refactor cannot leave a detached record writing through index -1.
    const acc = createLogStreamAccumulator({ maxLines: 2 })
    const events = [delta('a'), ev({ text: 'x' }), ev({ text: 'y' })]
    acc.push(events)
    expect(acc.lines().map((l) => l.text)).toEqual(['x', 'y'])

    acc.push([...events, delta('b')])
    const lines = acc.lines()
    expect(lines.map((l) => l.text)).toEqual(['y', 'b'])
    expect(lines).toHaveLength(2)
    expect(new Set(lines.map((l) => l.key)).size).toBe(2)
  })

  it('materializes the open tail once per push instead of re-joining it per chunk', () => {
    const original = Array.prototype.join
    let joins = 0
    let visited = 0
    const spy = vi.spyOn(Array.prototype, 'join').mockImplementation(function (
      this: unknown[],
      sep?: string
    ) {
      joins += 1
      visited += this.length
      return original.call(this, sep)
    })
    try {
      const acc = createLogStreamAccumulator()
      const batch = Array.from({ length: 1000 }, (_, i) => delta(String.fromCharCode(97 + (i % 26))))
      acc.push(batch)
      expect(acc.lines()).toHaveLength(1)
      expect(acc.lines()[0].text).toHaveLength(1000)
    } finally {
      spy.mockRestore()
    }
    expect(joins).toBe(1)
    // One 1,000-chunk join instead of the 999 cumulative joins (500,499 chunk visits) the
    // per-chunk write-back incurred.
    expect(visited).toBe(1000)
  })

  it('keeps one materialization per push across consecutive pushes on the same open line', () => {
    const original = Array.prototype.join
    let joins = 0
    const acc = createLogStreamAccumulator()
    acc.push([delta('a')])
    const spy = vi.spyOn(Array.prototype, 'join').mockImplementation(function (
      this: unknown[],
      sep?: string
    ) {
      joins += 1
      return original.call(this, sep)
    })
    try {
      acc.push([delta('a'), delta('b')])
    } finally {
      spy.mockRestore()
    }
    expect(joins).toBe(1)
    expect(acc.lines().map((l) => l.text)).toEqual(['ab'])
  })

  it('reset clears every line and restarts the stream', () => {
    const acc = createLogStreamAccumulator()
    acc.push([ev({ text: 'one' }), delta('partial')])
    expect(acc.lines().length).toBeGreaterThan(0)

    acc.reset()
    expect(acc.lines()).toEqual([])

    acc.push([ev({ text: 'after reset' })])
    expect(acc.lines().map((l) => l.text)).toEqual(['after reset'])
  })

  it('falls back to a clean state when the caller replaces its event array with a shorter one', () => {
    const acc = createLogStreamAccumulator()
    acc.push([ev({ text: 'one' }), ev({ text: 'two' }), ev({ text: 'three' })])
    acc.push([ev({ text: 'fresh' })])
    expect(acc.lines().map((l) => l.text)).toEqual(['fresh'])
  })
})

describe('buildLogLines backwards compatibility', () => {
  it('is still a pure one-shot projection', () => {
    const events = [delta('a'), delta('b'), ev({ text: 'tool', kind: 'tool_result' })]
    const first = buildLogLines(events)
    const second = buildLogLines(events)
    expect(first.map((l) => l.text)).toEqual(second.map((l) => l.text))
    expect(first.map((l) => l.text)).toEqual(['ab', 'tool'])
  })
})

describe('concurrent duo_review sessions (Issue #86)', () => {
  const e1 = (partial: Partial<LogEvent>): LogEvent =>
    ev({
      epoch: 2,
      round: 2,
      session_role: 'expert1',
      session_id: 'sess-e1',
      kind: 'assistant_message_delta',
      ...partial
    })

  const e2 = (partial: Partial<LogEvent>): LogEvent =>
    ev({
      epoch: 2,
      round: 2,
      session_role: 'expert2',
      session_id: 'sess-e2',
      kind: 'assistant_message_delta',
      ...partial
    })

  it('coalesces interleaved expert1 and expert2 deltas, snapshots, and session_idle without shattering', () => {
    const events: LogEvent[] = [
      e1({ text: 'Expert 1: ' }),
      e2({ text: 'Expert 2: ' }),
      e1({ text: 'code looks ' }),
      e2({ text: 'found a race ' }),
      e1({ text: 'clean.' }),
      e1({ kind: 'assistant_message', text: 'Expert 1: code looks clean.' }),
      e1({ kind: 'session_idle', text: '' }),
      e2({ text: 'in merge.' }),
      e2({ kind: 'assistant_message', text: 'Expert 2: found a race in merge. Please fix.' }),
      e2({ kind: 'session_idle', text: '' })
    ]

    // Verify both one-shot buildLogLines and frame-by-frame incremental streaming.
    const oneShot = buildLogLines(events)
    const acc = createLogStreamAccumulator()
    for (let i = 1; i <= events.length; i += 1) {
      acc.push(events.slice(0, i))
    }
    const streamed = acc.lines()

    for (const lines of [oneShot, streamed]) {
      expect(lines.map((l) => ({ role: l.role, kind: l.kind, text: l.text }))).toEqual([
        { role: 'expert1', kind: 'assistant_message_delta', text: 'Expert 1: code looks clean.' },
        {
          role: 'expert2',
          kind: 'assistant_message_delta',
          text: 'Expert 2: found a race in merge. Please fix.'
        },
        { role: 'expert1', kind: 'session_idle', text: '' },
        { role: 'expert2', kind: 'session_idle', text: '' }
      ])
    }
  })

  it('closes only the same session open delta on tool_execution_start while keeping concurrent sessions open', () => {
    const lines = buildLogLines([
      e1({ text: 'Checking ' }),
      e2({ text: 'Reviewing ' }),
      e1({ kind: 'tool_execution_start', text: 'read_file', tool_name: 'read_file' }),
      e1({ text: 'after tool' }),
      e2({ text: 'diff' })
    ])

    expect(lines.map((l) => ({ role: l.role, kind: l.kind, text: l.text }))).toEqual([
      { role: 'expert1', kind: 'assistant_message_delta', text: 'Checking ' },
      { role: 'expert2', kind: 'assistant_message_delta', text: 'Reviewing diff' },
      { role: 'expert1', kind: 'tool_execution_start', text: 'read_file' },
      { role: 'expert1', kind: 'assistant_message_delta', text: 'after tool' }
    ])
  })

  it('keeps concurrent open line indices consistent across maxLines truncation', () => {
    const acc = createLogStreamAccumulator({ maxLines: 2 })
    const batch1 = [e1({ text: 'e1-a' }), e2({ text: 'e2-1\ne2-2\ne2-3' })]
    acc.push(batch1)
    // Truncated to the last 2 lines: e1-a was evicted and orphaned; e2-3 remains open at index 1.
    expect(acc.lines().map((l) => l.text)).toEqual(['e2-2', 'e2-3'])

    const batch2 = [...batch1, e1({ text: 'e1-b' })]
    acc.push(batch2)
    // e1-b starts fresh at index 1; e2-3 shifts to index 0 and remains open.
    expect(acc.lines().map((l) => l.text)).toEqual(['e2-3', 'e1-b'])

    const batch3 = [...batch2, e2({ text: '-tail' })]
    acc.push(batch3)
    expect(acc.lines().map((l) => l.text)).toEqual(['e2-3-tail', 'e1-b'])
  })
})
