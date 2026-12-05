# Contract: Registry Scheduling API (slice 066)

Transport: Dapr actor RPC over JSON. Registry-owned keys are `snake_case`; nested `wontonsched`
values keep their Go field names (`Name`, `Count`, `LTarget`, `Operand`, `RTarget`, `Weight`).

## 1. Claim grant

Request:

```json
{
  "lease_key": "run-1/worker.a/e3",
  "owner_actor_type": "Node",
  "owner_actor_id": "run-1::worker.a",
  "required_arch": "linux/amd64",
  "require_host_sandbox": false,
  "run_id": "run-1",
  "node_addr": "worker.a",
  "milli_cpu": 3000,
  "memory_bytes": 3221225472,
  "requested_devices": [{"Name": "gpu", "Count": 1}],
  "constraints": [{"LTarget": "meta.pool", "Operand": "=", "RTarget": "gpu-ci"}],
  "affinities": [{"LTarget": "zone", "Operand": "=", "RTarget": "a", "Weight": 1}]
}
```

Response:

```json
{
  "granted": true,
  "lease_id": "lease-7",
  "lease_key": "run-1/worker.a/e3",
  "process_id": "proc-gpu-1",
  "app_id": "sofa-worker-proc-gpu-1",
  "run_id": "run-1",
  "node_addr": "worker.a",
  "milli_cpu": 3000,
  "memory_bytes": 3221225472,
  "device_ids": ["GPU-11111111"]
}
```

`reason`, `pending`, `retry_after`, `rejections` and `pending_queue_len` are omitted/zero on a grant.

## 2. Queued placeholder

```json
{
  "granted": false,
  "lease_key": "run-1/worker.a/e3",
  "pending": true,
  "retry_after": 25000000000,
  "pending_queue_len": 1,
  "reason": "queued: no fit (unhealthy_or_dead=0 host_disabled=0 constraint=0 cpu_memory=2 device=1 active_drain=1)",
  "rejections": {
    "cpu_memory": 2,
    "device": 1,
    "active_drain": 1
  },
  "milli_cpu": 4000,
  "memory_bytes": 4294967296,
  "run_id": "run-1",
  "node_addr": "worker.a"
}
```

`retry_after` is a Go `time.Duration` in nanoseconds (`DefaultClaimRetryInterval` = 25 s).
Consumers clamp it to `[1s, 25s]`. It is deliberately shorter than the 30 s
`DefaultPendingClaimTTL`: the reminder must renew the reservation strictly inside the expiry window
so ordinary jitter cannot erase the head's FIFO age. Expiry (`>= 30 s`) and queue pruning
(`> 30 s`) are unchanged.

Unsatisfiable-in-principle request (no single worker can ever fit it):

```json
{
  "granted": false,
  "pending": true,
  "retry_after": 25000000000,
  "reason": "insufficient cluster capacity: queued: no fit (unhealthy_or_dead=0 host_disabled=0 constraint=0 cpu_memory=0 device=3 active_drain=0)",
  "rejections": {
    "device": 3
  }
}
```

No `active_drain` reservation is created for that case.

## 3. Funnel summary

Zero-valued `PlacementRejections` counters are omitted from JSON (`omitempty`); the `Reason`
summary always renders all six dimensions in a fixed order.

`Reason` is `queued: no fit (<dimension>=<count> ...)` in the frozen dimension order
`unhealthy_or_dead, host_disabled, constraint, cpu_memory, device, active_drain`. Host-sandbox
denials additionally contain the legacy phrase `host sandbox`.

## 4. `ListProcesses`

Response (slice `067` observability):

```json
{
  "processes": [
    {
      "process_id": "proc-gpu-1",
      "app_id": "sofa-worker-proc-gpu-1",
      "max_concurrency": 4,
      "active_slots": 2,
      "arch": "linux/amd64",
      "status": "HEALTHY",
      "registered_at": "2026-01-01T00:00:00Z",
      "last_heartbeat_at": "2026-01-01T00:00:10Z",
      "total_milli_cpu": 8000,
      "allocatable_milli_cpu": 8000,
      "total_memory_bytes": 17179869184,
      "allocatable_memory_bytes": 17179869184,
      "attributes": {"zone": "a"}
    }
  ],
  "leases": [
    {
      "lease_id": "lease-1",
      "lease_key": "run-1/worker.a/e1",
      "process_id": "proc-gpu-1",
      "app_id": "sofa-worker-proc-gpu-1",
      "owner_actor_type": "Node",
      "owner_actor_id": "run-1::worker.a",
      "run_id": "run-1",
      "node_addr": "worker.a",
      "milli_cpu": 1000,
      "memory_bytes": 1073741824,
      "device_ids": ["GPU-11111111"]
    }
  ],
  "pending_queue": [
    {
      "lease_key": "run-1/worker.b/e1",
      "owner_actor_type": "Node",
      "owner_actor_id": "run-1::worker.b",
      "run_id": "run-1",
      "node_addr": "worker.b",
      "milli_cpu": 4000,
      "memory_bytes": 4294967296,
      "requested_devices": [{"Name": "gpu", "Count": 4}],
      "required_arch": "linux/amd64",
      "require_host_sandbox": false,
      "requested_at": "2026-01-01T00:00:20Z",
      "last_attempt_at": "2026-01-01T00:00:25Z",
      "attempts": 2,
      "last_rejections": {
        "device": 1
      }
    }
  ],
  "active_drain": {
    "lease_key": "run-1/worker.b/e1",
    "run_id": "run-1",
    "node_addr": "worker.b",
    "target_process_id": "proc-gpu-1",
    "milli_cpu": 4000,
    "memory_bytes": 4294967296,
    "requested_devices": [{"Name": "gpu", "Count": 4}],
    "reserved_at": "2026-01-01T00:00:20Z"
  }
}
```

`pending_queue` and `active_drain` are omitted when empty/nil.

## 5. Drain admission rule (normative)

A reserved worker `C` admits newcomer `S` iff, after simulating `S` on `C`, a free slot remains and
`AllocsFit` plus `DeviceAccounter.Assign` still succeed for the reserved head `H`. `H` itself always
bypasses the reservation. Reservations never exceed one per registry actor.

## 6. Drain eligibility and target selection (normative)

- **Eligibility**: the reservation belongs to the oldest **satisfiable** pending claim — the head of
  the subset of pending claims that some single healthy worker can host on empty capacity. A
  permanently unsatisfiable older entry (e.g. 8 GPUs on a 4-GPU cluster) keeps its FIFO queue
  position until its TTL but never owns the reservation, so a later blocked-but-satisfiable claim
  still acquires one.
- **Target selection**: every feasible empty worker is ranked by `ScoreCandidate` plus
  `0.01 × Σ Affinity.Score`, so the blueprint's "highest static affinity" rule decides between
  otherwise-equal candidates. Ties break deterministically by `process_id`.
- **Rebuild**: the reservation is rebuilt in full from the current queue entry on every retry
  (never a partial `reserved_at` refresh), and dropped when no registered worker fits the revised
  demand.

## 7. Queued-claim cancellation

A queued attempt owns a pending claim (`lease_key` with no `lease_id`). Cancelling it releases the
claim so the cancelled head stops denying capacity:

- `NodeActor.PauseNode` (`planned` and `immediate`) releases `"<run_id>/<node_addr>/e<epoch>"`.
- `MergeActor.CancelByRun` releases `"merge/<actor_id>/<request_id>/a<attempt+1>"` for every
  cancelled queued ticket.

Both go through `ReleaseSlot`, which also re-selects the next drain-eligible head.

## 8. Device handoff

`ClaimSlotResp.device_ids` is the scheduler's device selection. Both dispatch surfaces forward
exactly those IDs as `allocated_devices`:

```json
{
  "run_id": "run-1",
  "node_addr": "worker.a",
  "epoch": 3,
  "allocated_devices": ["GPU-11111111", "GPU-22222222"]
}
```

(`daemon.StartNodeRequest` for nodes, `daemon.RunMergeCandidateRequest` for merges.) Runtime NVIDIA
CDI injection and host CUDA visibility assignment are slice 065's frozen deliverable; slice 066
guarantees the grant is not a dead end.
