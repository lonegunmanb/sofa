# Contract — node detail `after_steps` (Slice 050c)

Frozen by this slice. Additive to the existing node-detail contract in
`docs/architecture-contract.md`.

## 1. Request

```
GET /api/v1/runs/{run_id}/nodes/{node_id}
GET /api/v1/runs/{run_id}/nodes/{node_id}?reveal_sensitive=true
Authorization: Bearer <APIToken>   (as today)
```

`node_id` is URL-decoded exactly as today (`decodeNodeIDParam`). No new parameter is introduced;
`reveal_sensitive` already exists for the run detail endpoint.

## 2. Response — host with a chain

`200 OK`, `Content-Type: application/json`:

```json
{
  "run_id": "run-050c",
  "node_addr": "worker.build",
  "status": "SUCCEEDED",
  "current_epoch": 1,
  "manual_paused": false,
  "summary": { "...unchanged...": true },
  "after_steps": [
    {
      "index": 0,
      "address": "action.github_pr.upsert_pr",
      "kind": "action",
      "status": "SUCCEEDED",
      "output": {"pr_url": "https://github.com/o/r/pull/7"},
      "updated_url": "https://github.com/o/r/pull/7",
      "updated_branch": "sofa/run/worker-build",
      "updated_sha": "abc123"
    },
    {
      "index": 1,
      "address": "action.tool.notify",
      "kind": "action",
      "status": "FAILED",
      "error_message": "boom"
    }
  ]
}
```

Notes:

- `after_steps` is ordered by `index` ascending; every step is present exactly once.
- `output_masked` appears only when `true`.
- Empty `kind` / `address` / `updated_*` / `error_message` keys are omitted.
- `index` is always present (0 is meaningful).
- Existing fields (`summary`, `checkpoints`, `decision_cards`, `artifacts`, `outcome`, …) keep
  their existing shapes. The single exception is a sensitive `summary.after_steps[].output`, which
  is replaced by a `<sensitive>` wire value (and an undecodable one is dropped) to satisfy the
  "no plaintext anywhere in the body" rule; all other summary bytes are unchanged.

## 3. Response — node without a chain

For a `worker` or `merge` whose `after` list is empty (or was never resolved), the response has
**no** `after_steps` key:

```json
{ "run_id": "run-050c", "node_addr": "merge.all", "status": "SUCCEEDED", "...": "..." }
```

`"after_steps": null` and `"after_steps": []` are both non-conforming.

## 4. Status enumeration

`status` is `node.NodeStatus`:

| Value | Meaning |
|-------|---------|
| `PENDING` | step seeded, not dispatched |
| `QUEUED_SLOT` | accepted as in-flight (parity; not assigned by 050b) |
| `RUNNING` | dispatched, awaiting result |
| `SUCCEEDED` | step completed successfully |
| `FAILED` | step failed; host/run fail |

## 5. Redaction rules

1. `isSensitive` is derived from the persisted `run.WireValue` metadata:
   `Sensitive || HasMarks || len(SensitivePaths) > 0 || val.HasMarkDeep(golden.SensitiveMark)`.
2. Without `reveal_sensitive=true`, a sensitive step emits
   `"output": "<sensitive>"` and `"output_masked": true`. The plaintext MUST NOT appear anywhere in
   the response body.
3. With `reveal_sensitive=true`, the step output is rendered via `renderCtyValue(val, true)`.
4. A non-sensitive output is rendered via `renderCtyValue(val, reveal)`.

## 6. Edge / error behaviour

| Condition | Behaviour |
|-----------|-----------|
| `Output == nil` | step present, no `output` key |
| `Output.Unknown == true` | step present, no `output` key |
| corrupt `TypeJSON` / `ValueJSON` | decode error ignored, step present, no `output`, HTTP 200 |
| decoded value is null/unknown | step present, no `output` key |
| render error | step present, no `output` key |
| run not found | `404` (existing behaviour) |
| node not found in run state | `404` (existing behaviour) |
| `merge` host | served from run summary; no `GetNodeState` call |

One bad step never fails the whole node-detail request.

## 7. Compatibility

`after_steps` is purely additive. Readers that ignore unknown keys are unaffected; existing
`summary.after_steps` (nested) remains available and unchanged.
