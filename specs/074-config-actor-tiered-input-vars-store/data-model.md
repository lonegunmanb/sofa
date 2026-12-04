# Data Model: Tiered `Input Variables` store

## Persistence (`vars_store_v1`)

### `storedVar`

| Field | JSON tag | Type | Notes |
|-------|----------|------|-------|
| `Value` | `value` | `json.RawMessage` | Compact valid JSON document (string/number/bool/array/object) |
| `Sensitive` | `sensitive` | `bool` | Write-only classification |
| `UpdatedAt` | `updated_at` | `time.Time` | UTC write timestamp |

### `persistedVarsStore`

| Field | JSON tag | Type | Notes |
|-------|----------|------|-------|
| `Global` | `global` | `map[string]storedVar` | Single global tier |
| `Namespaces` | `namespaces,omitempty` | `map[string]map[string]storedVar` | Normalized namespace name → vars |
| `Runs` | `runs,omitempty` | `map[string]map[string]storedVar` | Trimmed run ID → vars |

`clone()` returns a fully independent copy: every nested map is reallocated and every
`json.RawMessage` byte slice is copied. Empty nested buckets are dropped on write (`setBucket`), so
`DeleteRunScope`/`DeleteVar` never persist empty maps.

Tier lookup helpers mirror `persistedStore`:

```
bucket(scope, ns, runID) -> map[string]storedVar
setBucket(scope, ns, runID, bucket) // removes the tier entry when bucket is empty
```

## RPC payloads

### `VarInput` (upsert item)

```json
{ "name": "repo_url", "value": "\"https://example.com/repo.git\"", "sensitive": false }
```

### `VarEntryView` (list item)

```json
{
  "name": "repo_url",
  "value": "\"https://example.com/repo.git\"",
  "sensitive": false,
  "is_set": true,
  "scope": "global",
  "namespace": "dev",
  "run_id": "r1",
  "updated_at": "2026-11-30T10:00:00Z"
}
```

`value` uses `omitempty` and is **always `nil`** when `Sensitive == true`, so the serialized JSON has
no `value` key at all. `is_set` is `true` for every stored entry.

### Requests / responses

| Struct | Fields (exact JSON tags) |
|--------|--------------------------|
| `UpsertVarsReq` | `scope`, `namespace,omitempty`, `run_id,omitempty`, `entries` |
| `UpsertVarsResp` | `updated,omitempty` (sorted name list) |
| `DeleteVarReq` | `scope`, `namespace,omitempty`, `run_id,omitempty`, `name` |
| `DeleteVarResp` | `deleted` |
| `ListVarsReq` | `scope`, `namespace,omitempty`, `run_id,omitempty` |
| `ListVarsResp` | `scope`, `namespace,omitempty`, `run_id,omitempty`, `vars` (name-sorted, non-nil) |
| `ResolveVarsForPlanReq` | `namespace,omitempty`, `run_id,omitempty` |
| `ResolveVarsForPlanResp` | `values`, `sensitive_names,omitempty`, `source_scopes,omitempty` |

### Resolution view

```
Values[name]        = winning tier's compact JSON value
SourceScopes[name]  = ScopeGlobal | ScopeNamespace | ScopeRun (the winning tier)
SensitiveNames      = sorted unique names sensitive in ANY considered tier
```

Overlay order: `Global` → `Namespace(NormalizeNamespace(req.Namespace))` → `Run(trim(req.RunID))`
(the run layer is applied only when the trimmed run ID is non-empty).

## Error sentinel

`ErrInvalidVarValue = errors.New("config: invalid input variable JSON value")` — returned for blank
or malformed JSON; the message never embeds the offending value.
