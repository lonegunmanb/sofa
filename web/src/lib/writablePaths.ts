/**
 * Issue #167 writable_paths helpers shared by the decision card and node writable-path panels.
 *
 * The wire contract is tri-state:
 *   - `null` / `undefined` -> unrestricted (the whole workspace is writable)
 *   - `[]`                  -> explicitly read-only
 *   - non-empty string[]    -> restricted to the listed workspace-relative globs
 */

export type WritableScopeKind = 'unrestricted' | 'read-only' | 'restricted'
export type WritablePathGrantEligibility = 'pending' | 'eligible' | 'settled' | 'not-applicable'

export const TERMINAL_NODE_STATUSES: ReadonlySet<string> = new Set(['SUCCEEDED', 'FAILED'])
export const SETTLED_GRANT_NODE_STATUSES: ReadonlySet<string> = new Set([
  'SUCCEEDED',
  'FAILED',
  'FALLBACK_TRIGGERED'
])

export function isTerminalNodeStatus(status: string | null | undefined): boolean {
  return typeof status === 'string' && TERMINAL_NODE_STATUSES.has(status)
}

export function isWritablePathGrantSettledStatus(status: string | null | undefined): boolean {
  return typeof status === 'string' && SETTLED_GRANT_NODE_STATUSES.has(status)
}

interface WritablePathEligibilityDetail {
  status?: string | null
  initial_writable_paths?: string[] | null
  worker_config?: { source?: string | null } | null
  summary?: { kind?: string | null } | null
}

/**
 * Grants are only accepted by the actor once dispatch has resolved the static scope and while the
 * node is not terminal/fallback-settled. Missing detail, a pre-dispatch ("plan") projection, a
 * PENDING node or a detail without a resolved tri-state field is treated as pending.
 *
 * Coordinator projections (dynamic_worker/serialized_worker) and other non-worker node kinds are
 * never executable worker instances: they keep null scopes and have no dispatch config, and the
 * actor rejects grants for them as unresolved. Treat them as not-applicable so the panel never
 * labels them unrestricted or offers a grant form.
 */
export function writablePathGrantEligibility(
  detail: WritablePathEligibilityDetail | null | undefined
): WritablePathGrantEligibility {
  if (!detail) return 'pending'
  if (detail.summary && detail.summary.kind !== 'worker') return 'not-applicable'
  if (isWritablePathGrantSettledStatus(detail.status)) return 'settled'
  if (
    detail.worker_config?.source === 'plan' ||
    detail.status === 'PENDING' ||
    detail.initial_writable_paths === undefined
  ) {
    return 'pending'
  }
  return 'eligible'
}

export function writableScopeKind(paths: string[] | null | undefined): WritableScopeKind {
  if (paths === null || paths === undefined) return 'unrestricted'
  if (paths.length === 0) return 'read-only'
  return 'restricted'
}

export function writableScopeLabel(paths: string[] | null | undefined): string {
  const kind = writableScopeKind(paths)
  if (kind === 'unrestricted') return 'Unrestricted (whole workspace writable)'
  if (kind === 'read-only') return 'Read-only (no writable paths)'
  return (paths ?? []).join(', ')
}

/**
 * Parse a newline separated glob input into trimmed, de-duplicated entries. Commas are valid path
 * and Go path.Match character-class characters (e.g. docs/chapter[1,2].md, docs/Paris, Texas.md),
 * so only newlines separate entries.
 */
export function parseWritablePathInput(raw: string | null | undefined): string[] {
  if (!raw) return []
  const seen = new Set<string>()
  const out: string[] = []
  for (const part of raw.split(/\r?\n/)) {
    const trimmed = part.trim()
    if (!trimmed || seen.has(trimmed)) continue
    seen.add(trimmed)
    out.push(trimmed)
  }
  return out
}

/** Merge requested/selected and custom paths, preserving order without duplicates. */
export function mergeWritablePaths(...groups: Array<readonly string[] | null | undefined>): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  for (const group of groups) {
    if (!group) continue
    for (const raw of group) {
      const trimmed = raw.trim()
      if (!trimmed || seen.has(trimmed)) continue
      seen.add(trimmed)
      out.push(trimmed)
    }
  }
  return out
}
