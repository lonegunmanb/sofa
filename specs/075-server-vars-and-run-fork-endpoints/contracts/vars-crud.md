# Contract: `/api/v1/vars` CRUD

**Feature**: `075-server-vars-and-run-fork-endpoints`

All endpoints are behind the existing authenticated group (`Authorization: Bearer <APIToken>` when
`APIToken` is configured).

## GET /api/v1/vars

Query: `scope` (`global|namespace|run`, default `namespace`), `namespace` (default `default`),
`run_id` (required when `scope=run`).

| Status | Condition | Body |
|--------|-----------|------|
| 200 | ok | `{"scope":…,"namespace":…,"run_id":…,"vars":[…]}` |
| 400 | invalid scope / missing run_id | `{"error":"…"}` |
| 401 | unauthenticated | `{"error":"unauthorized"}` |
| 500 | actor failure | `{"error":"…"}` |

Sensitive entries are emitted by `ConfigActor` with `value` omitted; the handler additionally
projects a fresh slice (defensive test) so no `Value` field can survive.

## PUT /api/v1/vars

Body:

```json
{
  "scope": "namespace",
  "namespace": "default",
  "run_id": "",
  "entries": [{ "name": "api_key", "value": "\"s3cr3t\"", "sensitive": true }]
}
```

| Status | Condition |
|--------|-----------|
| 200 | `{"updated":["api_key"]}` |
| 400 | `ErrInvalidKeyName`, `ErrInvalidScope`, `ErrInvalidVarValue`, malformed JSON |
| 401 | unauthenticated |
| 409 | `ErrKindConflict` |
| 500 | other actor failure |

## DELETE /api/v1/vars/{name}

Query: `scope`, `namespace`, `run_id` (same semantics as GET).

| Status | Condition |
|--------|-----------|
| 200 | `{"deleted":true}` |
| 400 | invalid scope / invalid name |
| 401 | unauthenticated |
| 500 | actor failure |

`deleted` is `false` when the name was absent (idempotent delete).

## Zero-clue guarantee

For every response of these three endpoints:

- a sensitive entry MUST NOT include `value`;
- MUST NOT include any prefix/suffix, byte length, hash, mask or placeholder derived from the value;
- MUST NOT fall back to the HCL default.
