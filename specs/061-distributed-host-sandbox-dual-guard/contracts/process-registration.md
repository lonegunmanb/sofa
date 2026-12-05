# Contract: Worker Process Registration with Host Capability

**Surface**: `ProcessRegistryActor.RegisterProcess` (Dapr actor method)
**Producer**: `WorkerDaemon.Start`, `WorkerDaemon.selfFenceAndRotate`
**Consumer**: `ProcessRegistryActor`, scheduler (`selectLeastLoadedWorker`)

## Request (`registry.RegisterProcessReq`)

```jsonc
{
  "process_id": "6f1c...",              // required, non-empty
  "app_id": "sofa-worker-6f1c",         // required, non-empty
  "max_concurrency": 2,                 // > 0
  "arch": "darwin/arm64",               // worker's own GOOS/GOARCH (native host pool)
  "total_milli_cpu": 8000,
  "allocatable_milli_cpu": 7200,
  "total_memory_bytes": 17179869184,
  "allocatable_memory_bytes": 16106127360,
  "attributes": {
    "os": "darwin",
    "arch": "arm64",
    "runtime": "container,host",        // "host" present only when --allow-host-sandbox
    "cpu.cores": "8",
    "memory.total": "17179869184"
  },
  "devices": [],
  "allow_host_sandbox": true            // NEW (slice 061), zero value false
}
```

### Rules

- `allow_host_sandbox` is **required to be present and `true`** for the worker to be
  eligible for `RequireHostSandbox` claims. Absent (old worker) decodes as `false`.
- The field is a pure advertisement; it does not by itself permit any execution. The
  daemon's own gates (see `worker-execution-gate.md`) remain authoritative.
- `runtime` in `attributes` SHOULD contain `host` iff `allow_host_sandbox == true`
  (produced by `sysinfo.Probe`). Consumers MUST NOT derive scheduling decisions from
  `attributes["runtime"]`; `allow_host_sandbox` is the single authoritative bit.

## Response (`registry.RegisterProcessResp`)

```jsonc
{ "registered": true, "status": "HEALTHY", "heartbeat_interval_ms": 5000 }
```

Unchanged by this slice.

## Persistence Rules

| Path | `ProcessRecord.AllowHostSandbox` |
| --- | --- |
| New `process_id` | set from the request |
| Existing HEALTHY record (refresh) | **overwritten** from the request (current options win) |
| Existing DEAD record | rejected before any field is written (unchanged) |

## Backward Compatibility

- An old daemon omits the field → registers `false` → simply never selected for host work.
- An old control plane ignores the field → host claims are never issued (it has no
  `RequireHostSandbox` producer).
