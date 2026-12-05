# Contract — `GET /api/v1/workers` & `sofa workers list`

**Feature**: `067-workers-api-cli-and-webui-observability`
**Stability**: additive; no existing endpoint or field changes.

## 1. HTTP endpoint

```
GET /api/v1/workers[?include_dead=true]
Authorization: Bearer <api-token>
```

### 1.1 Authentication

- Identical to every other `/api/v1/*` route: `bearerAuthMiddleware`. When
  `server.Config.APIToken` is non-empty, a missing or non-matching token yields `401`.
- In `--dev` tokenless mode the route is unauthenticated like the rest of the API.
- Registered **inside** the authenticated router group; it is not public and not exempt.

### 1.2 Query parameters

| Parameter | Type | Default | Behaviour |
|-----------|------|---------|-----------|
| `include_dead` | bool | `false` | When `true`, includes `DEAD` processes. Accepts `true`/`1`/`TRUE` (case-insensitive); anything else is treated as `false`. |

No other parameters are recognised; unknown parameters are ignored (forward compatible).

### 1.3 Status codes

| Code | Condition | Body |
|------|-----------|------|
| `200` | Snapshot produced | `WorkersResponse` |
| `400` | Method other than `GET`/`HEAD` | `{"error":"method not allowed"}` |
| `401` | Missing/invalid bearer token | `{"error":"unauthorized"}` |
| `500` | `ListProcesses` returned an error | `{"error":"<message>"}` |
| `503` | `server.Config.Workers == nil` | `{"error":"process registry is not configured"}` |

Error bodies always match the existing `writeJSONError` shape: `{"error": "<string>"}`.

### 1.4 Response

`Content-Type: application/json; charset=utf-8`. Body is exactly `WorkersResponse` from
[`data-model.md`](./data-model.md). Key guarantees:

1. `workers` is **sorted ascending by `process_id`** and never `null`.
2. `active_leases` is **sorted ascending by `acquired_at`**, tie-broken by `lease_key`, never
   `null`.
3. `devices` preserves group/instance declaration order, one entry per
   `NodeDeviceGroup.Instances[]`, never `null`.
4. `pending_claims` preserves registry FIFO order, never `null`.
5. `pending_queue_depth == len(pending_claims)`.
6. `active_drain` is `null` or a single object with `target_process_id`.
7. `reserved_for_drain` appears on **at most one** worker: the one whose `process_id`
   equals `active_drain.target_process_id`.
8. No credential, environment, or secret material is ever serialized.
9. The response is a pure function of registry state; no caching layer, no ETag, no
   mutation.

### 1.5 Example

```bash
curl -s -H "Authorization: Bearer $SOFA_TOKEN" \
  'http://127.0.0.1:8080/api/v1/workers?include_dead=true' | jq .
```

```json
{
  "workers": [
    {
      "process_id": "cpu-1",
      "app_id": "sofa-worker",
      "status": "HEALTHY",
      "allow_host_sandbox": true,
      "attributes": {
        "os": "linux",
        "arch": "amd64",
        "hostname": "cpu-1-host",
        "runtime": "docker,podman",
        "meta.pool": "gpu-ci"
      },
      "resources": {
        "total_milli_cpu": 16000,
        "allocatable_milli_cpu": 16000,
        "used_milli_cpu": 3500,
        "total_memory_bytes": 17179869184,
        "allocatable_memory_bytes": 17179869184,
        "used_memory_bytes": 3221225472,
        "active_slots": 2,
        "max_concurrency": 8
      },
      "active_leases": [
        {
          "lease_key": "merge-run-1",
          "run_id": "run-1",
          "node_addr": "worker.merge",
          "milli_cpu": 2000,
          "memory_bytes": 1073741824,
          "device_ids": ["GPU-0"]
        }
      ],
      "devices": [],
      "reserved_for_drain": {
        "lease_key": "drain-run-2",
        "run_id": "run-2",
        "node_addr": "worker.seed",
        "milli_cpu": 4000,
        "memory_bytes": 2147483648,
        "requested_gpu_count": 2
      }
    }
  ],
  "pending_queue_depth": 1,
  "pending_claims": [
    {
      "lease_key": "claim-run-3",
      "run_id": "run-3",
      "node_addr": "worker.train",
      "milli_cpu": 8000,
      "memory_bytes": 4294967296,
      "requested_gpu_count": 2,
      "required_arch": "amd64",
      "require_host_sandbox": false,
      "requested_at": "2026-01-01T00:00:00Z",
      "attempts": 3,
      "last_rejections": {
        "unhealthy_or_dead": 0,
        "host_disabled": 0,
        "constraint": 2,
        "cpu_memory": 0,
        "device": 1,
        "active_drain": 1
      }
    }
  ],
  "active_drain": {
    "lease_key": "drain-run-2",
    "run_id": "run-2",
    "node_addr": "worker.seed",
    "target_process_id": "cpu-1",
    "milli_cpu": 4000,
    "memory_bytes": 2147483648,
    "requested_gpu_count": 2,
    "reserved_at": "2026-01-01T00:00:00Z"
  }
}
```

## 2. CLI contract

```
sofa workers list [--all] [--json] [--server URL] [--token TOKEN]
```

| Flag | Effect |
|------|--------|
| `--all` | Sends `include_dead=true`. |
| `--json` | Prints the pretty-printed `WorkersResponse` instead of the table. |
| `--server`, `--token` | Inherited from `clientFlags`; identical resolution order to every other command. |

### 2.1 Default table

Header, verbatim:

```
PROCESS_ID  HOST/OS  STATUS  CPU (USED/ALLOC)  MEMORY (USED/ALLOC)  GPUS (USED/HEALTHY/TOTAL)  NOTES
```

Columns:

| Column | Format | Example |
|--------|--------|---------|
| `PROCESS_ID` | `process_id` | `cpu-1` |
| `HOST/OS` | `<hostname or process_id>/<os>` | `cpu-1-host/linux` |
| `STATUS` | `status` | `HEALTHY` |
| `CPU (USED/ALLOC)` | `<used_cores> / <alloc_cores>` one decimal | `3.5 / 16.0` |
| `MEMORY (USED/ALLOC)` | `<used_gib> / <alloc_gib>` one decimal | `3.0 / 16.0` |
| `GPUS (USED/HEALTHY/TOTAL)` | `<leased>/<healthy>/<total>` | `1/1/2` |
| `NOTES` | derived, `,`-joined, `-` when empty | `reserved-queue-#1,host-enabled` |

Derived notes, in order: `reserved-queue-#1` (worker has `reserved_for_drain`),
`host-enabled` (`allow_host_sandbox == true`).

### 2.2 Pending queue footer

Printed only when `pending_queue_depth > 0`:

```
Pending Queue
LEASE_KEY   RUN   NODE   CPU   MEMORY   GPUS   ATTEMPTS   REJECTIONS
claim-run-3 run-3 worker.train 8.0 / 4.0GiB 2gpu 3 unhealthy_or_dead=0 host_disabled=0 constraint=2 cpu_memory=0 device=1 active_drain=1
```

The final `REJECTIONS` column is exactly
`registry.PlacementRejections.Summary()`, i.e. all six dimensions are always printed.

### 2.3 Exit codes

| Code | Condition |
|------|-----------|
| `0` | Snapshot printed (including empty fleet). |
| `1` | Transport error, non-2xx (`APIError` formatting), or malformed JSON. |

`401` prints the existing `APIError` text and exits `1`; it never prints a partial table.

## 3. Compatibility

- Additive only. No existing struct, route, flag, or file changes semantics.
- The DTO field set is intentionally a superset-safe subset of `registry` types: adding a
  registry field does not change this contract until the projection is updated.
- `sofa workers` is a new command group; `sofa --help` gains one line.
