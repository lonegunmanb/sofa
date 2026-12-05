# Heartbeat `devices` Wire Contract

## Payload

```json
{
  "process_id": "proc-1",
  "active_tasks": 1,
  "devices": [
    {
      "vendor": "nvidia",
      "type": "gpu",
      "model": "NVIDIA L4",
      "attributes": {"memory": "25757220864", "is_mig": "false"},
      "instances": [
        {"id": "GPU-1111", "healthy": false, "health_desc": "GPU is lost"}
      ]
    }
  ]
}
```

- `devices` is `omitempty`: a CPU-only worker omits the key entirely (wire-compatible with
  pre-064 peers).
- Only `healthy` / `health_desc` are authoritative in a heartbeat; every other field is
  informational, and the registry keeps its own cached IDs/attributes/order.

## Read surface

The merged health is read back through the existing `ProcessRegistry`/`ListProcesses` actor
response: each persisted `ProcessRecord` carries `devices`, so anything that already drives that
actor API sees the refreshed values with no extra API on our side.

This slice ships **no** operator read surface of its own. Deferred to slice `067` (which owns
worker observability): `GET /api/v1/workers`, the dashboard `WorkersView`, WebSocket worker views
and a `sofa worker list` subcommand. In particular there is no tracked REST/WebSocket/dashboard
consumer of `ListProcesses` today, and this contract does not claim one.

## Tuple identity is field-wise

Group identity is `(vendor, type, model, attributes["memory"], attributes["is_mig"])` compared
**field by field**, never by joining the fields into one delimited string: with a joined key,
`(nvidia, gpu, A|B)` and `(nvidia|gpu, A, B)` would compare equal and a report could bypass the
same-vendor constraint.

## Registry merge algorithm

```
existing.Devices = mergeDeviceHealth(existing.Devices, req.Devices)
```

1. `out := devicehealth.Clone(existing.Devices)` — caller slices are never aliased into actor
   state, and reads stay isolated. The implementation is shared with the daemon's degraded-probe
   overlay (`internal/devicehealth.OverlayHealth`), so this algorithm exists in exactly one place.
2. For each reported group, find the cached group with the same
   `(vendor, type, model, attributes["memory"], attributes["is_mig"])`.
3. For each reported instance, resolve its target in this order:
   a. the group matched in (2), when that group owns the instance `id`;
   b. otherwise, the **same vendor** group that owns the instance `id` — the constrained
      identity rule. The slice-063 probe may rename a group's `model`/`memory` while reporting
      an unhealthy card, so a bare full-tuple match would drop real health updates; the
      instance UUID plus the vendor is the only identity a heartbeat may use.
   Never match on a bare `id`: a report from another vendor must not overwrite a cached card.
4. Overwrite only `Healthy` and `HealthDesc`; the registry keeps its own IDs, attributes and
   ordering.
5. Reported groups/instances with no match are ignored (a heartbeat may not inject new
   hardware). Cached groups/instances absent from the report are untouched.
6. Process `Status`, `LastHeartbeat`, `ActiveTasks`, leases and task assignments are managed by
   the existing heartbeat code and are never changed by the merge.

## Guarantees

| Scenario | Guarantee |
|----------|-----------|
| Card 2 flips to unhealthy | `instances[1].healthy == false`, `health_desc` from the driver; card 1 stays healthy |
| Active lease on the process | Lease preserved; `ClaimSlot`-issued assignment unchanged |
| Heartbeat with `devices: null` | Cached device health untouched (including a previous `false`) |
| Heartbeat reports a subset of instances | Unreported cached instances untouched |
| Report from a different vendor reuses a cached instance id | Ignored; cached card unchanged |
| Probe renames `model`/`memory` for a known unhealthy card | `healthy`/`health_desc` still update (same vendor + instance id) |
| Unknown `process_id` | Existing error path unchanged; nothing created |
| Process status before merge | `HEALTHY` before and after; never `DEAD` |
| JSON round-trip | `devices` survives marshal/unmarshal with `healthy:false` intact |
