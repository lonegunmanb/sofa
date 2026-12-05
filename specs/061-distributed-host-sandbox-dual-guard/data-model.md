# Data Model: Slice 061 — Distributed Host Sandbox Dual Guard

**Feature Directory**: `specs/061-distributed-host-sandbox-dual-guard/`

All additions are **additive booleans with a zero value of `false`** (fail closed). No
existing JSON field is renamed, retyped, or removed, so both directions of a rolling
upgrade decode safely: an old worker that omits the field registers `false`, and an old
control plane that does not read it simply cannot schedule host work.

## 1. `registry.ProcessRecord` (`internal/actor/registry/types.go`)

| Field | Type | JSON | Default | Meaning |
| --- | --- | --- | --- | --- |
| `AllowHostSandbox` | `bool` | `allow_host_sandbox,omitempty` | `false` | The worker's operator enabled `--allow-host-sandbox`; only such a record may receive a `RequireHostSandbox` claim. |

Persisted inside the actor state blob (`process_registry_actor_v1` keys), therefore
survives failover and sidecar restart exactly like every other capacity field.

## 2. `registry.RegisterProcessReq`

| Field | Type | JSON | Default | Meaning |
| --- | --- | --- | --- | --- |
| `AllowHostSandbox` | `bool` | `allow_host_sandbox,omitempty` | `false` | Capability advertisement from the worker daemon. |

**Lifecycle**: written by `WorkerDaemon.Start` and re-written by
`selfFenceAndRotate` after a self-fence, so a fenced-then-rotated worker keeps advertising
the capability. On refresh (`existing` record path) the value is assigned
unconditionally together with capacity — the daemon's current options are authoritative.

## 3. `registry.ClaimSlotReq`

| Field | Type | JSON | Default | Meaning |
| --- | --- | --- | --- | --- |
| `RequireHostSandbox` | `bool` | `require_host_sandbox,omitempty` | `false` | The task executes in a `runtime = "host"` sandbox and only a capable worker may be granted. |

Callers that omit the field keep the exact pre-slice behaviour.

## 4. `registry.ClaimSlotResp`

Unchanged shape. `Reason` gains one new possible value:

| Condition | `Granted` | `Reason` |
| --- | --- | --- |
| No HEALTHY / capacity / arch match (existing) | `false` | `no healthy worker with available capacity` |
| `RequireHostSandbox` and no capable candidate | `false` | `no healthy worker allows host sandbox execution (requires --allow-host-sandbox)` |

In both cases the caller's existing retry loop re-claims later; no lease is created and
`ActiveSlots` is not incremented.

## 5. `server.Config` (`internal/server/server.go`)

| Field | Type | Default | Meaning |
| --- | --- | --- | --- |
| `AllowHostSandbox` | `bool` | `false` | Control-plane admission policy for host-runtime plans. Evaluated as `DevMode || AllowHostSandbox`. |

## 6. `daemon.Options` (`internal/worker/daemon/daemon.go`)

| Field | Type | Default | Meaning |
| --- | --- | --- | --- |
| `AllowHostSandbox` | `bool` | `false` | Worker-side authorisation for direct OS execution. Combined with `DevMode` by `hostSandboxAllowed()`. |

Derived predicate used by every gate:

```go
func (d *WorkerDaemon) hostSandboxAllowed() bool {
    return d.opts.DevMode || d.opts.AllowHostSandbox
}
```

## 7. CLI surface

| Command | Flag | Env | Default | Effective value |
| --- | --- | --- | --- | --- |
| `sofa server` | `--allow-host-sandbox` | `SOFA_ALLOW_HOST_SANDBOX` (`ParseBool`) | `false` | `dev \|\| flag \|\| env` |
| `sofa worker` | `--allow-host-sandbox` | — (explicit flag only) | `false` | flag |

`sofa worker` deliberately ignores the environment variable: the capability authorises
OS-level execution on that machine and must be stated on its command line (see
`research.md` R5).

## 8. Capability advertisement (already implemented by slice `062`)

`internal/sysinfo.Probe` appends `host` to `attributes["runtime"]` when
`ProbeOptions.AllowHostSandbox` is set:

```
runtime = "container"                  (default worker)
runtime = "container,host"             (--allow-host-sandbox)
```

The attribute is informational for operators; the authoritative scheduling bit is
`ProcessRecord.AllowHostSandbox`.

## 9. State transitions

```
WorkerDaemon.Start
  └─ RegisterProcess{AllowHostSandbox: opts.AllowHostSandbox}
        ├─ create  : ProcessRecord.AllowHostSandbox = req.AllowHostSandbox
        └─ refresh : ProcessRecord.AllowHostSandbox = req.AllowHostSandbox

WorkerDaemon.selfFenceAndRotate
  └─ RegisterProcess{newPID, AllowHostSandbox: opts.AllowHostSandbox}   (identical)

ClaimSlot{RequireHostSandbox: true}
  └─ selectLeastLoadedWorker(processes, requiredArch:"", requireHost:true)
        ├─ 0 candidates → Granted:false, host-capability reason  (no lease, no slot)
        └─ ≥1 candidate → lease on the least-loaded capable worker
```

## 10. Compatibility Matrix

| Control plane | Worker | Host plan create | Host dispatch |
| --- | --- | --- | --- |
| default | default | 422 | impossible (never scheduled) |
| `--allow-host-sandbox` | default | 201 | claim queued forever (`Granted:false`, host reason) |
| default | `--allow-host-sandbox` | 422 | impossible (no run) |
| `--allow-host-sandbox` | `--allow-host-sandbox` | 201 | granted to the least-loaded capable worker |
| `--dev` | `--dev` (co-located) | 201 | granted (unchanged pre-slice behaviour) |
