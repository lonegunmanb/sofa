import { describe, expect, it } from 'vitest'
import { ensureSyntaxTree } from '@codemirror/language'
import { EditorState } from '@codemirror/state'
import { highlightTree } from '@lezer/highlight'
import { hcl } from 'codemirror-lang-hcl'
import { buildEditorTheme, hclHighlightStyle } from './hclEditorTheme'

/**
 * The grammar emits `labelName` for block labels, `operator` for heredoc openers and
 * `special(brace)` for template interpolation delimiters. `highlightTree` with the custom style
 * alone shows exactly which ranges the shipped theme actually colors.
 */
const DOC = [
  'worker "impl" {',
  '  sandbox = "base"',
  '  # note',
  '  script = <<-EOT',
  '    echo ${self.name}',
  '  EOT',
  '}',
  ''
].join('\n')

interface StyleSpan {
  from: number
  to: number
  classes: string
}

function highlightedSpans(): StyleSpan[] {
  const state = EditorState.create({ doc: DOC, extensions: [hcl()] })
  const tree = ensureSyntaxTree(state, DOC.length, 5000)
  if (!tree) throw new Error('HCL syntax tree was not produced')
  const spans: StyleSpan[] = []
  highlightTree(tree, hclHighlightStyle, (from, to, classes) => {
    spans.push({ from, to, classes })
  })
  return spans
}

function classesAt(spans: StyleSpan[], offset: number): string {
  return spans.find((span) => span.from <= offset && span.to > offset)?.classes ?? ''
}

function requireOffset(needle: string, delta = 0): number {
  const index = DOC.indexOf(needle)
  expect(index, `fixture must contain ${needle}`).toBeGreaterThan(-1)
  return index + delta
}

describe('buildEditorTheme', () => {
  it('returns different extensions for dark and light', () => {
    const dark = buildEditorTheme('dark')
    const light = buildEditorTheme('light')
    expect(dark).not.toBe(light)
    expect(Array.isArray(dark)).toBe(true)
    expect(Array.isArray(light)).toBe(true)
  })
})

describe('hclHighlightStyle', () => {
  it('colors every construct the blueprint requires, including labels and heredocs', () => {
    const spans = highlightedSpans()

    // Block label (`tags.labelName`) and block type.
    expect(classesAt(spans, requireOffset('impl'))).not.toBe('')
    expect(classesAt(spans, requireOffset('worker'))).not.toBe('')
    // Heredoc opener `<<-` (`tags.operator`) and its identifier.
    expect(classesAt(spans, requireOffset('<<-'))).not.toBe('')
    // Template interpolation delimiters (`tags.special(tags.brace)`): `${` and the closing `}`.
    expect(classesAt(spans, requireOffset('${'))).not.toBe('')
    expect(classesAt(spans, requireOffset('${self.name}') + '${self.name}'.length - 1)).not.toBe('')
    // Attribute names, strings and comments.
    expect(classesAt(spans, requireOffset('sandbox'))).not.toBe('')
    expect(classesAt(spans, requireOffset('base'))).not.toBe('')
    expect(classesAt(spans, requireOffset('# note'))).not.toBe('')
  })
})
