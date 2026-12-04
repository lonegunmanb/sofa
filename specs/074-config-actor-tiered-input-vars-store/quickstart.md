# Quickstart: Tiered `Input Variables` RPCs

Examples use the actor client stub (`ConfigActor` singleton ID `global`).

## 1. Upsert a mixed batch into a namespace

```json
// UpsertVarsReq
{
  "scope": "namespace",
  "namespace": "dev",
  "entries": [
    { "name": "repo_url", "value": "\"https://example.com/repo.git\"", "sensitive": false },
    { "name": "work_api_key", "value": "\"sk-live-9876543210abcdef\"", "sensitive": true },
    { "name": "auth_cfg", "value": "{\"token\":\"secret-xyz\"}", "sensitive": true }
  ]
}
```

```json
// UpsertVarsResp
{ "updated": ["auth_cfg", "repo_url", "work_api_key"] }
```

## 2. List the namespace tier (redacted)

```json
// ListVarsReq
{ "scope": "namespace", "namespace": "dev" }
```

```json
// ListVarsResp
{
  "scope": "namespace",
  "namespace": "dev",
  "vars": [
    { "name": "auth_cfg", "sensitive": true, "is_set": true, "scope": "namespace", "namespace": "dev", "updated_at": "2026-11-30T10:00:00Z" },
    { "name": "repo_url", "value": "\"https://example.com/repo.git\"", "sensitive": false, "is_set": true, "scope": "namespace", "namespace": "dev", "updated_at": "2026-11-30T10:00:00Z" },
    { "name": "work_api_key", "sensitive": true, "is_set": true, "scope": "namespace", "namespace": "dev", "updated_at": "2026-11-30T10:00:00Z" }
  ]
}
```

Sensitive entries have no `value` key at all.

## 3. Resolve for plan compilation

```json
// ResolveVarsForPlanReq
{ "namespace": "dev", "run_id": "r1" }
```

```json
// ResolveVarsForPlanResp
{
  "values": {
    "a": "\"ns\"",
    "b": "99",
    "repo_url": "\"https://example.com/repo.git\"",
    "secret_k": "\"g-sec\""
  },
  "sensitive_names": ["secret_k", "work_api_key"],
  "source_scopes": { "a": "namespace", "b": "run", "repo_url": "namespace", "secret_k": "global" }
}
```

## 4. Delete one variable

```json
// DeleteVarReq
{ "scope": "run", "run_id": "r1", "name": "b" }
```

```json
// DeleteVarResp
{ "deleted": true }
```

## 5. Destroy a run scope

```json
// DeleteRunScopeReq
{ "run_id": "r1" }
```

```json
// DeleteRunScopeResp
{ "deleted_count": 3 }
```

Counts both Env/Secret entries and input variables for the run.
