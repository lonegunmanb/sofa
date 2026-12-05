# Contract: Host-Capability-Aware Slot Claim

**Surface**: `ProcessRegistryActor.ClaimSlot` (Dapr actor method)
**Producers**: `NodeActor` (node tasks), `MergeActor` (merge candidates)
**Consumer**: the requesting actor's dispatch retry loop

## Request (`registry.ClaimSlotReq`)

```jsonc
{
  "lease_key": "run/<run_id>/node/<addr>/epoch/3",
  "owner_actor_type": "NodeActor",
  "owner_actor_id": "<run_id>:<node_addr>",
  "required_arch": "",                  // NEW semantics for host claims: MUST be empty
  "require_host_sandbox": true          // NEW (slice 061), zero value false
}
```

### Producer rules

| Task | `required_arch` | `require_host_sandbox` |
| --- | --- | --- |
| Container sandbox | container platform key (unchanged) | `false` |
| `runtime = "host"` sandbox | `""` | `true` |

- `NodeActor` decides by resolving `workerspec.BlockAddress(Worker.Sandbox)` into
  `StartOrResumeReq.Sandboxes` and comparing `Runtime == sandboxspec.HostRuntime`.
- `MergeActor` decides directly from `CandidateTicket.Sandbox.Runtime`.
- Any other value of `required_arch` for a host claim is a **producer bug**: it re-pins the
  container platform and can make native host workers unschedulable.

## Response (`registry.ClaimSlotResp`)

Granted:

```jsonc
{ "granted": true, "lease_id": "…", "lease_key": "…", "process_id": "…", "app_id": "…" }
```

Not granted (host capability missing):

```jsonc
{
  "granted": false,
  "reason": "no healthy worker allows host sandbox execution (requires --allow-host-sandbox)"
}
```

### Selection algorithm (order-insensitive predicates)

```
candidates = { p ∈ Processes |
      p.Status          == HEALTHY
   && 0 < p.MaxConcurrency && p.ActiveSlots < p.MaxConcurrency
   && (requiredArch == "" || p.Arch == requiredArch)
   && (!requireHostSandbox || p.AllowHostSandbox)
}
best = argmin over candidates of ActiveSlots/MaxConcurrency
       (ties: larger remaining capacity, then lexicographic ProcessID)
```

## Invariants

1. **INV-3 (no fallback)**: when `require_host_sandbox` is `true`, a process with
   `AllowHostSandbox == false` is **never** returned, even if it is the only candidate or
   the least loaded one.
2. **Idempotency (capability-aware)**: an existing non-DEAD lease for `lease_key` is
   returned as-is before any selection runs — **but only if it satisfies the same
   predicates as fresh allocation**. Concretely, when `require_host_sandbox` is `true`
   and the lease-owning process now has `AllowHostSandbox == false` (for example the
   capability was withdrawn through a re-registration of the same `process_id`), the
   claim MUST fail closed with the reason above instead of reusing the lease. The lease
   itself is **left intact**: unlike a DEAD-owner lease, that worker may still be
   executing the task, so releasing or transferring the slot would risk double
   execution — it frees through the normal release/outcome flow. Stale leases owned by a
   DEAD or missing process are still cleaned up first, as before.
3. **No side effects on failure**: a `granted:false` response creates no lease, does
   not increment `ActiveSlots`, and (on the idempotent-reuse path) does not delete or
   reassign the pre-existing lease.
4. **Existing behaviour preserved**: when `require_host_sandbox` is `false`, selection is
   identical to the pre-slice algorithm for every input.
