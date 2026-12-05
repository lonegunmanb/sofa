import type { Diagnostic } from '@codemirror/lint'
import type { Text } from '@codemirror/state'
import type { AvailableSymbols, HclDiagnostic } from '../api/types'

export type EditorThemeMode = 'dark' | 'light'

/** A label the editor offers as a completion candidate. */
export interface SymbolCompletion {
  label: string
  type: string
  detail: string
}

/**
 * The server already returns fully qualified references (`sandbox.go_dev`,
 * `go_tool.submit_slice_plan.id`, `mcp.github.tool.search.id`, `self.qc.criteria`); older
 * projections may still send bare names, so qualification is idempotent rather than unconditional.
 */
const SYMBOL_TABLES: ReadonlyArray<{
  key: keyof AvailableSymbols
  namespace: string
  detail: string
}> = [
  { key: 'sandboxes', namespace: 'sandbox', detail: 'sandbox' },
  { key: 'harnesses', namespace: 'harness', detail: 'harness' },
  { key: 'model_providers', namespace: 'model_provider', detail: 'model_provider' },
  { key: 'tools', namespace: 'go_tool', detail: 'go_tool' },
  { key: 'mcp_tools', namespace: 'mcp', detail: 'mcp tool' },
  { key: 'mcp_resources', namespace: 'mcp', detail: 'mcp resource' },
  { key: 'self_attrs', namespace: 'self', detail: 'self' }
]

function qualify(name: string, namespace: string): string {
  const trimmed = name.trim()
  if (!trimmed) return ''
  return trimmed.startsWith(`${namespace}.`) ? trimmed : `${namespace}.${trimmed}`
}

/** Stable, deduplicated completion labels derived from the server's symbol tables. */
export function symbolCompletions(symbols?: AvailableSymbols): SymbolCompletion[] {
  if (!symbols) return []
  const out: SymbolCompletion[] = []
  const seen = new Set<string>()
  for (const table of SYMBOL_TABLES) {
    for (const name of symbols[table.key] ?? []) {
      const label = qualify(name, table.namespace)
      if (!label || seen.has(label)) continue
      seen.add(label)
      out.push({ label, type: 'property', detail: table.detail })
    }
  }
  return out
}

/**
 * Translate server diagnostics (1-based line/column, both optional) into CodeMirror ranges. The
 * underline runs from the reported column to the end of that line, and both endpoints stay inside
 * that line so a position at (or beyond) the line end can never bleed into the next line.
 */
export function toCmDiagnostics(diags: HclDiagnostic[] | undefined, doc: Text): Diagnostic[] {
  if (!diags?.length) return []
  const out: Diagnostic[] = []
  for (const diag of diags) {
    if (!diag || typeof diag !== 'object') continue
    const range = diagnosticRange(diag, doc)
    // A reported but unusable line cannot be underlined without guessing; skip that entry only, so
    // one malformed diagnostic can never reject the whole mapping and hide its valid siblings.
    if (!range) continue
    out.push({ severity: 'error' as const, ...range, message: diagnosticMessage(diag) })
  }
  return out
}

function diagnosticMessage(diag: HclDiagnostic): string {
  const summary = diag.summary ?? ''
  return diag.detail ? `${summary}: ${diag.detail}` : summary
}

/**
 * Normalise one raw diagnostic from `ApiError.payload` (typed `unknown`) into the shape the editor
 * consumes. Every coordinate crossing this boundary becomes a validated 1-based integer or is
 * dropped, so no downstream caller can ever be handed an unresolved position:
 *
 * - a missing `line` is kept as missing (the whole first line is underlined);
 * - a `line` that is present but not a finite number >= 1 drops the entry, because guessing a
 *   position would underline unrelated text;
 * - an unusable `column` is dropped, which degrades the underline to the start of the line.
 */
export function normalizeDiagnostic(value: unknown): HclDiagnostic | null {
  if (typeof value !== 'object' || value === null) return null
  const raw = value as { summary?: unknown; detail?: unknown; line?: unknown; column?: unknown }
  if (typeof raw.summary !== 'string') return null
  const out: HclDiagnostic = { summary: raw.summary }
  if (typeof raw.detail === 'string') out.detail = raw.detail
  if (raw.line !== undefined && raw.line !== null) {
    const line = coordinate(raw.line)
    if (line === undefined) return null
    out.line = line
  }
  const column = coordinate(raw.column)
  if (column !== undefined) out.column = column
  return out
}

/** A 1-based wire coordinate, or `undefined` when it is absent or not a usable number. */
function coordinate(value: unknown): number | undefined {
  if (typeof value !== 'number' || !Number.isFinite(value)) return undefined
  const rounded = Math.floor(value)
  return rounded >= 1 ? rounded : undefined
}

function diagnosticRange(diag: HclDiagnostic, doc: Text): { from: number; to: number } | null {
  // `ApiError.payload` is `unknown`, so coordinates are re-validated here rather than trusted.
  const reportedLine = (diag as { line?: unknown }).line
  const lineNo = coordinate(reportedLine)
  if (lineNo === undefined) {
    const absent = reportedLine === undefined || reportedLine === null
    // No position reported: highlight the whole first line. A malformed one: drop the entry.
    return absent ? { from: 0, to: doc.line(1).to } : null
  }
  const line = doc.line(Math.min(lineNo, doc.lines))
  const column = coordinate((diag as { column?: unknown }).column)
  const offset = column && column > 1 ? Math.min(column - 1, line.length) : 0
  return { from: line.from + offset, to: line.to }
}
