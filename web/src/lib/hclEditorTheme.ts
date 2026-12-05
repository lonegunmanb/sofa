import { HighlightStyle, syntaxHighlighting } from '@codemirror/language'
import { EditorView } from '@codemirror/view'
import { tags } from '@lezer/highlight'
import type { EditorThemeMode } from './hclSymbols'

export type { EditorThemeMode } from './hclSymbols'

/**
 * Blueprint §3.1: every color comes from a CSS custom property so the editor follows the resolved
 * theme (explicit prop or root `data-theme`) instead of baking in component-local palette values.
 */
export function buildEditorTheme(mode: EditorThemeMode) {
  const dark = mode === 'dark'
  const baseTheme = EditorView.theme(
    {
      '&': {
        color: 'var(--cm-fg)',
        backgroundColor: 'var(--cm-bg)',
        height: '100%',
        fontSize: '13px'
      },
      '.cm-content': {
        caretColor: 'var(--cm-cursor)',
        fontFamily:
          'ui-monospace, SFMono-Regular, "SF Mono", Menlo, Consolas, "Liberation Mono", monospace'
      },
      '.cm-cursor, .cm-dropCursor': { borderLeftColor: 'var(--cm-cursor)' },
      '&.cm-focused .cm-selectionBackground, .cm-selectionBackground, .cm-content ::selection': {
        backgroundColor: 'var(--cm-selection)'
      },
      '.cm-gutters': {
        backgroundColor: 'var(--cm-gutter-bg, var(--cm-bg))',
        color: 'var(--cm-gutter-fg)',
        border: 'none'
      },
      '.cm-activeLine': { backgroundColor: 'var(--cm-active-line)' },
      '.cm-activeLineGutter': { backgroundColor: 'var(--cm-active-line)' },
      '.cm-tooltip': {
        backgroundColor: 'var(--surface-elevated, var(--cm-bg))',
        color: 'var(--cm-fg)',
        border: '1px solid var(--border, var(--cm-gutter-fg))'
      },
      '.cm-tooltip-autocomplete > ul > li[aria-selected]': {
        backgroundColor: 'var(--cm-selection)',
        color: 'var(--cm-fg)'
      },
      '.cm-diagnostic-error': { borderLeftColor: 'var(--danger, #e5484d)' }
    },
    { dark }
  )

  return [baseTheme, syntaxHighlighting(hclHighlightStyle)]
}

/** The HCL grammar's real emitted tags mapped onto the CSS-variable tokens. */
export const hclHighlightStyle = HighlightStyle.define([
  { tag: tags.keyword, color: 'var(--cm-syn-keyword, var(--cm-token-keyword))' },
  { tag: tags.string, color: 'var(--cm-syn-string, var(--cm-token-string))' },
  { tag: tags.number, color: 'var(--cm-token-number)' },
  {
    tag: [tags.comment, tags.lineComment, tags.blockComment],
    color: 'var(--cm-syn-comment, var(--cm-token-comment))'
  },
  {
    tag: [tags.propertyName, tags.attributeName, tags.variableName],
    color: 'var(--cm-syn-variable, var(--cm-token-property))'
  },
  { tag: [tags.bool, tags.null], color: 'var(--cm-token-number)' },
  { tag: tags.typeName, color: 'var(--cm-syn-keyword, var(--cm-token-keyword))' },
  // Tags the HCL grammar really emits for constructs the default palette leaves unstyled:
  // `BlockLabel!` -> labelName, `HeredocStart` -> operator,
  // `TemplateInterpolationStart|End` / `StripMarker` -> special(brace).
  { tag: tags.labelName, color: 'var(--cm-token-label)' },
  {
    tag: [
      tags.operator,
      tags.arithmeticOperator,
      tags.logicOperator,
      tags.compareOperator,
      tags.controlOperator,
      tags.definitionOperator,
      tags.derefOperator
    ],
    color: 'var(--cm-token-operator)'
  },
  {
    tag: [tags.special(tags.brace), tags.special(tags.controlKeyword)],
    color: 'var(--cm-token-interpolation)'
  },
  {
    tag: [tags.brace, tags.paren, tags.squareBracket, tags.punctuation, tags.separator],
    color: 'var(--cm-token-punctuation)'
  }
])
