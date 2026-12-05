# Contract: types (`web/src/api/types.ts`)

Feature: `079-webui-vars-outputs-drawer-and-fork-flow`
Source of truth: `specs/075-server-vars-and-run-fork-endpoints/contracts/*`

```ts
export type VariableUIKind = 'string' | 'number' | 'bool' | 'complex'
export type VarScope = 'global' | 'namespace' | 'run'
export type PersistScope = 'none' | 'namespace' | 'global'

export interface RunVariableItemView {
  name: string
  kind: VariableUIKind
  type_expr: string
  description?: string
  sensitive: boolean
  nullable: boolean
  has_default: boolean
  is_custom?: boolean
  is_set: boolean
  source_scope: string
  value?: unknown // NEVER present when sensitive === true
}

export interface RunVariablesResponse {
  run_id: string
  namespace: string
  vars: RunVariableItemView[]
}

export interface VarUpsertEntry {
  name: string
  value: unknown
  sensitive: boolean
}

export interface ForkRunPayload {
  namespace?: string
  persist_scope?: PersistScope
  vars?: Record<string, unknown>
  new_custom?: VarUpsertEntry[]
}

export interface ForkRunResponse {
  run_id: string
  namespace: string
  status: RunStatus
  plan_sha256: string
}
```

Supporting type (mirrors Go `config.VarEntryView`):

```ts
export interface VarEntryView {
  name: string
  value?: unknown
  sensitive: boolean
  is_set: boolean
  scope: VarScope
  namespace?: string
  run_id?: string
  updated_at: string
}
```

Rules
- `value` MUST NOT be declared non-optional; a sensitive row omits it.
- `PersistScope` excludes `run`: fork never persists the run tier.
- `kind` stays the closed UI union; the component normalises unknown schema kinds to `complex`.
