import { describe, expect, it } from 'vitest'
import { Text } from '@codemirror/state'
import { normalizeDiagnostic, symbolCompletions, toCmDiagnostics } from './hclSymbols'

// `Text.of` splits on '\n'; line 2 ('bbb') spans [4,7), line 3 ('ccc') spans [8,11).
const doc = Text.of(['aaa', 'bbb', 'ccc'])

describe('symbolCompletions', () => {
  it('keeps the fully qualified wire labels from the server without duplicating namespaces', () => {
    const completions = symbolCompletions({
      sandboxes: ['sandbox.go_dev'],
      harnesses: ['harness.copilot', 'harness.agy'],
      model_providers: ['model_provider.work'],
      tools: ['go_tool.submit_slice_plan.id'],
      mcp_tools: ['mcp.github.tool.search.id'],
      mcp_resources: ['mcp.repo.read'],
      self_attrs: ['self.prompt', 'self.qc.criteria']
    })

    expect(completions.map((c) => c.label)).toEqual([
      'sandbox.go_dev',
      'harness.copilot',
      'harness.agy',
      'model_provider.work',
      'go_tool.submit_slice_plan.id',
      'mcp.github.tool.search.id',
      'mcp.repo.read',
      'self.prompt',
      'self.qc.criteria'
    ])
  })

  it('still qualifies bare names produced by older server projections', () => {
    const completions = symbolCompletions({
      sandboxes: ['base'],
      tools: ['shell'],
      self_attrs: ['name']
    })

    expect(completions.map((c) => c.label)).toEqual(['sandbox.base', 'go_tool.shell', 'self.name'])
  })

  it('dedupes repeated labels and keeps a stable order', () => {
    const completions = symbolCompletions({
      sandboxes: ['sandbox.go_dev', 'go_dev', 'sandbox.go_dev'],
      self_attrs: ['self.prompt', 'prompt']
    })

    expect(completions.map((c) => c.label)).toEqual(['sandbox.go_dev', 'self.prompt'])
    expect(new Set(completions.map((c) => c.label)).size).toBe(completions.length)
  })

  it('returns an empty list for undefined symbols', () => {
    expect(symbolCompletions(undefined)).toEqual([])
  })
})

describe('toCmDiagnostics', () => {
  it('underlines from the reported column to the end of that line', () => {
    const [diag] = toCmDiagnostics([{ summary: 'bad', line: 2, column: 3 }], doc)

    expect(diag.from).toBe(6)
    expect(diag.to).toBe(7)
    expect(diag.severity).toBe('error')
    expect(diag.message).toBe('bad')
  })

  it('underlines the whole line when the column is 1', () => {
    const [diag] = toCmDiagnostics([{ summary: 'bad', line: 2, column: 1 }], doc)

    expect(diag.from).toBe(4)
    expect(diag.to).toBe(7)
  })

  it('never extends past the reported line when the column lands on the line end', () => {
    const [diag] = toCmDiagnostics([{ summary: 'bad', line: 2, column: 4 }], doc)

    expect(diag.from).toBe(7)
    expect(diag.to).toBe(7)
  })

  it('clamps a column beyond the line end inside that line', () => {
    const [diag] = toCmDiagnostics([{ summary: 'bad', line: 2, column: 99 }], doc)

    expect(diag.from).toBe(7)
    expect(diag.to).toBe(7)
  })

  it('clamps a line beyond the document to the last line', () => {
    const [diag] = toCmDiagnostics([{ summary: 'bad', line: 99, column: 99 }], doc)

    expect(diag.from).toBe(11)
    expect(diag.to).toBe(11)
  })

  it('appends detail to the message and highlights the first line when no position is reported', () => {
    const [diag] = toCmDiagnostics([{ summary: 'bad', detail: 'extra' }], doc)

    expect(diag.message).toBe('bad: extra')
    expect(diag.from).toBe(0)
    expect(diag.to).toBe(3)
  })

  it('returns an empty list when the server sent no diagnostics', () => {
    expect(toCmDiagnostics(undefined, doc)).toEqual([])
    expect(toCmDiagnostics([], doc)).toEqual([])
  })

  it('drops only the entry with an unusable line and keeps its valid sibling', () => {
    const diags = toCmDiagnostics(
      [
        { summary: 'bad position', line: 'not a line' } as unknown as { summary: string; line: number },
        { summary: 'valid position', line: 3, column: 3 }
      ],
      doc
    )

    expect(diags).toHaveLength(1)
    expect(diags[0]).toMatchObject({ from: 10, to: 11, message: 'valid position' })
  })

  it('falls back to the first line when only the column is malformed', () => {
    const [diag] = toCmDiagnostics(
      [{ summary: 'bad column', line: 2, column: 'x' } as unknown as { summary: string }],
      doc
    )

    expect(diag).toMatchObject({ from: 4, to: 7 })
  })
})

describe('normalizeDiagnostic', () => {
  // Every hostile shape the wire can carry for the optional coordinates. `ApiError.payload` is
  // `unknown`, so these arrive untyped and must never reach CodeMirror unresolved.
  const unusable = [NaN, Infinity, -Infinity, 0, -2, '3', '', {}, [], true, () => 1]

  it.each(unusable)('drops an entry whose line is not a usable coordinate (%p)', (bad) => {
    expect(normalizeDiagnostic({ summary: 'bad position', line: bad })).toBeNull()
  })

  it.each(unusable)('keeps the entry but omits an unusable column (%p)', (bad) => {
    expect(normalizeDiagnostic({ summary: 'bad column', line: 3, column: bad })).toEqual({
      summary: 'bad column',
      line: 3
    })
  })

  it('keeps a missing position so the first line can be underlined', () => {
    expect(normalizeDiagnostic({ summary: 'no position' })).toEqual({ summary: 'no position' })
    expect(normalizeDiagnostic({ summary: 'null position', line: null, column: null })).toEqual({
      summary: 'null position'
    })
  })

  it('floors fractional coordinates to a 1-based integer', () => {
    expect(normalizeDiagnostic({ summary: 'fractional', line: 3.7, column: 2.2 })).toEqual({
      summary: 'fractional',
      line: 3,
      column: 2
    })
  })

  it('keeps a string detail and rejects a non-string summary', () => {
    expect(normalizeDiagnostic({ summary: 'bad', detail: 'extra' })).toEqual({
      summary: 'bad',
      detail: 'extra'
    })
    expect(normalizeDiagnostic({ detail: 'extra' })).toBeNull()
    expect(normalizeDiagnostic(undefined)).toBeNull()
    expect(normalizeDiagnostic('invalid')).toBeNull()
  })

  it('lets a normalised entry survive the CodeMirror mapping without throwing', () => {
    const normalised = normalizeDiagnostic({ summary: 'valid position', line: 3, column: 3 })
    expect(normalised).not.toBeNull()
    expect(toCmDiagnostics([normalised as { summary: string }], doc)).toMatchObject([
      { from: 10, to: 11, message: 'valid position' }
    ])
  })
})
