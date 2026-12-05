# Data Model — 079 WebUI Vars/Outputs Drawer & One-Click Fork

All shapes are the JSON wire projections documented by slice `075`; the UI adds no server state.

## `VariableUIKind`

```ts
type VariableUIKind = 'string' | 'number' | 'bool' | 'complex'
```

The server may also emit schema kinds outside this set (e.g. `list`, `object`). The drawer maps any
unknown kind to the `complex` textarea so no variable is unrenderable.

## `VarScope` / `PersistScope`

```ts
type VarScope = 'global' | 'namespace' | 'run'
type PersistScope = 'none' | 'namespace' | 'global'
```

`none` maps to `run` for `upsertVars` and to `""`/`none` for `forkRun.persist_scope`.

## `RunVariableItemView` (`GET /api/v1/runs/{id}/vars`)

| Field | Type | UI rule |
|---|---|---|
| `name` | string | row key, filter target, `data-testid` suffix |
| `kind` | VariableUIKind | control selector |
| `type_expr` | string | muted subtitle |
| `description?` | string | muted hint |
| `sensitive` | boolean | zero-clue branch |
| `nullable` | boolean | informational |
| `has_default` | boolean | informational |
| `is_custom?` | boolean | “自定义” badge |
| `is_set` | boolean | sensitive placeholder suffix (`已设置` / `未设置`) |
| `source_scope` | string | badge (`plan_snapshot`, `run`, `namespace`, `global`, `hcl_default`, `unset`) |
| `value?` | unknown | always absent/null for sensitive rows |

## `RunVariablesResponse`

```ts
{ run_id: string; namespace: string; plan_sha256?: string; vars: RunVariableItemView[] }
```

## `VarEntryView` (supporting, `GET /api/v1/vars`)

```ts
{ name, value?, sensitive, is_set, scope, namespace?, run_id?, updated_at }
```

Mirrors Go `config.VarEntryView`; sensitive rows carry no `value`.

## `VarUpsertEntry` (`PUT /api/v1/vars` `entries[]`)

```ts
{ name: string; value: unknown; sensitive: boolean }
```

`value` is a JSON literal: string → `"s"`, number → `8`, bool → `true`, complex → parsed JSON.

## `ForkRunPayload` (`POST /api/v1/runs/{id}/fork`)

```ts
{ namespace?: string; persist_scope?: PersistScope; vars?: Record<string, unknown>; new_custom?: VarUpsertEntry[] }
```

`vars` holds only changed non-sensitive values and explicitly edited sensitive drafts.

## `ForkRunResponse`

```ts
{ run_id: string; namespace: string; status: RunStatus; plan_sha256: string }
```

## Local UI state (component only)

```ts
interface VarEditState {
  name: string
  kind: VariableUIKind
  typeExpr: string
  description: string
  sensitive: boolean
  isSet: boolean
  isCustom: boolean
  sourceScope: string
  raw: string          // text/number/complex draft (non-sensitive)
  boolValue: boolean
  error: string        // inline complex/number error
  editing: boolean     // sensitive only
  draft: string        // sensitive only; NEVER serialized to a prop
  revealDraft: boolean // sensitive eye toggle
}

interface CustomVarState {
  id: number
  name: string
  kind: 'string' | 'number' | 'bool'
  raw: string
  boolValue: boolean
  sensitive: boolean
  persistScope: PersistScope
}
```

State machine for sensitive rows:

```
locked(is_set) --btn-edit-secret--> editing{draft:'', revealDraft:false}
editing --cancel--> locked{draft:'', revealDraft:false}
editing --save/fork success--> locked{draft:'', revealDraft:false, editing:false}
```

Invariants
1. No DOM node holds a server value for a sensitive row.
2. `upsertVars`/`forkRun` include a sensitive row **iff** `editing && draft !== ''`.
3. After any successful request every `draft` is `''`, `revealDraft` is `false`.
