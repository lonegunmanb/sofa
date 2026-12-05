# Contract: client methods (`web/src/api/client.ts`)

Feature: `079-webui-vars-outputs-drawer-and-fork-flow`
All methods go through `apiJSON`/`apiRequest`, so `ApiError(status, message)` is preserved and the
`Authorization: Bearer <token>` header behaviour is unchanged.

## `getRunVars(runId: string): Promise<RunVariablesResponse>`

```
GET /api/v1/runs/${encodeURIComponent(runId)}/vars
```

## `listVars(scope: VarScope, opts?: { namespace?: string; runId?: string }): Promise<VarEntryView[]>`

```
GET /api/v1/vars?scope=<scope>[&namespace=<ns>][&run_id=<id>]
```

- `namespace` query defaults to `default` when `scope === 'namespace'`.
- `run_id` is forwarded when supplied (and required by the server for `scope=run`).
- Unwraps `{ vars: VarEntryView[] }`.

## `upsertVars(scope, entries, opts?): Promise<void>`

```
PUT /api/v1/vars
Content-Type: application/json

{
  "scope": "namespace" | "global" | "run",
  "namespace": "default",        // namespace scope only
  "run_id": "run-1",             // run scope only
  "entries": [{ "name": "a", "value": "x", "sensitive": false }]
}
```

`value` is a JSON literal (string is JSON-quoted) because the server decodes
`config.VarInput.Value` as `json.RawMessage`.

## `deleteVar(name, scope, opts?): Promise<void>`

```
DELETE /api/v1/vars/${encodeURIComponent(name)}?scope=<scope>[&namespace=<ns>][&run_id=<id>]
```

## `forkRun(runId, payload): Promise<ForkRunResponse>`

```
POST /api/v1/runs/${encodeURIComponent(runId)}/fork
Content-Type: application/json

{
  "namespace": "default",
  "persist_scope": "none" | "namespace" | "global",
  "vars": { "parallelism": 8 },
  "new_custom": [{ "name": "extra", "value": "\"x\"", "sensitive": false }]
}
```

## Errors

| Status | UI handling |
|---|---|
| 400 / 401 / 404 / 409 / 500 | `vars-error-banner` shows `ApiError.message`; form state kept |
| 422 | `vars-error-banner` shows the server message **verbatim**; form state kept for retry |
| network | message shown; form state kept |
