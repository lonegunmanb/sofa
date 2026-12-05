# Research: Slice 061 — Distributed Host Sandbox Dual Guard

**Feature Directory**: `specs/061-distributed-host-sandbox-dual-guard/`

## R1 — Where the existing host guard lives today (investigated before designing)

| Surface | Existing behaviour | File / symbol |
| --- | --- | --- |
| API create run | `!DevMode && planHasHostSandbox(...)` → 422 `sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode` | `internal/server/handlers.go` `handleCreateRun` |
| Worker `start_node` | `rejectHostSandboxes(req.Sandboxes)` → error unless `DevMode` | `internal/worker/daemon/daemon.go` |
| Worker `run_merge_candidate` | same helper with a single-entry map | `internal/worker/daemon/daemon.go` |
| Worker `execute_action` | inline `!DevMode && tool && host` check **and** `AllowHost: d.opts.DevMode` on the tool-handler options | `internal/worker/daemon/daemon.go`, `internal/action/runtime/tool_handler.go` |
| Worker `poll_trap` probe | inline `!DevMode && host` check **and** a second `AllowHost: d.opts.DevMode` | `internal/worker/daemon/daemon.go` |
| Scheduler | `selectLeastLoadedWorker(processes, requiredArch)` — HEALTHY + capacity + `Arch` equality only | `internal/actor/registry/actor.go` |
| Capability probe | `sysinfo.Probe` already appends `host` to the `runtime` attribute when `ProbeOptions.AllowHostSandbox` is set | `internal/sysinfo/probe.go` |

Two conclusions fixed the design:

1. `sysinfo.Probe` **already** implements the capability advertisement; slice `062`
   reserved the option explicitly for `061`. No probe change is needed — the flag merely
   has to reach it.
2. The daemon gate is **two-layered** for tools/traps: the early rejection plus the
   `AllowHost` option on the tool handler. Changing only the early rejection would still
   fail inside `tool_handler.go`, so both layers must use the same predicate.

## R2 — Why the capability must be persisted in the registry

The control plane selects workers, and it only knows what workers registered. The
alternative (a live Dapr invocation per candidate) would add a network round-trip inside
the scheduling critical path and would break the registry's single-authoritative-state
model. Persisting one boolean in `ProcessRecord` is additive and idempotent: old workers
simply register `false`.

## R3 — Selecting the worker-side sandbox to inspect

`StartOrResumeReq.Sandboxes` is **not** a per-node catalog: `extractNodeResourceCatalog`
copies every `sandbox` block from the root plan, every parent plan, and the current plan,
each under three keys (canonical address, raw address, simple name). Therefore the only
correct way to decide "is this node a host task?" is to resolve the **selected** block
reference, exactly as the blueprint says:

```go
addr := workerspec.BlockAddress(spec.Worker.Sandbox)
cfg, ok := spec.Sandboxes[addr]
requireHost := ok && cfg.Runtime == sandboxspec.HostRuntime
```

`workerspec.BlockAddress` is the same helper the worker runner uses to resolve the block,
so the two sides cannot drift. `MergeActor` already carries the resolved
`sandboxspec.SandboxConfig` in `CandidateTicket.Sandbox`, so it needs no lookup.

## R4 — Why `RequiredArch` must be emptied only for host claims

`server.RunStartDefaults.RequiredArch` is derived from the **container** runtime platform
(`detectTargetPlatformBestEffort` → `linux/amd64`). A native host worker on `darwin/arm64`
registers `Arch = darwin/arm64`; keeping the container arch on a host claim would make it
unschedulable. Host execution does not depend on the container platform, so the claim omits
the restriction and matching is delegated to the normal least-loaded comparison among
host-capable workers.

**Homogeneous host pool rule**: because `RequiredArch` is empty for host claims, any
host-capable worker is a candidate regardless of its own `GOOS/GOARCH`. Operators running
a cross-platform host pool must therefore keep the host pool **homogeneous** per
host-task class (same OS/arch family, same toolchain and shell) or split plans per
platform; the scheduler does not interleave `linux/amd64` and `darwin/arm64` host workers
by intent. Container work keeps the strict platform pin and is unaffected.

## R5 — Env-variable scope decision

`SOFA_ALLOW_HOST_SANDBOX` is honoured by `sofa server` only.

- The server flag is a **control-plane policy**: it decides whether host plans may be
  admitted at all.
- The worker flag is a **per-machine safety decision**: it authorises direct OS-level
  execution of agent workloads on that specific machine. A stray environment variable in a
  worker container/systemd unit must never silently authorise that. Workers therefore
  require the explicit `--allow-host-sandbox` argument.

This matches the blueprint text, which lists the env variable only for the server surface.

## R6 — Precedence and dev override

```
flag true  → true
env  true  → true
otherwise  → false
--dev      → true   (unconditional, applied last)
```

`--dev` is applied last so the value is idempotent and cannot be turned off by an
inconsistent flag/env combination; this is what makes INV-1 (100 % backward compatible)
mechanically true rather than a matter of care.

## R7 — Rejection reason wording

`ClaimSlot` already returns `Granted: false` for capacity exhaustion and callers retry. The
host-capability case reuses the same control flow with a distinct reason:

```
no healthy worker allows host sandbox execution (requires --allow-host-sandbox)
```

Distinguishing the cause matters operationally: "capacity" suggests waiting,
"capability" suggests starting a worker with the flag.

## R8 — Rejected alternatives

| Alternative | Why rejected |
| --- | --- |
| Reject at plan parse (HCL) | Schema is frozen by `038`/`060`; a decode-level rejection would break `--dev` and every existing host plan. |
| Filter host tasks only at `RunActor` dispatch time | Leaves a wasted dispatch + worker error round-trip; the registry predicate is free. |
| New `host_capable` attribute on the worker instead of a struct field | `runtime` already exists and is what `sysinfo.Probe` emits; adding a scheduling-only attribute would duplicate truth. |
| Wrap `selectLeastLoadedWorker` in a new scheduler | AGENTS.md forbids scheduler growth beyond the capability filter; the blueprint explicitly scopes this slice to the predicate. |
| Narrow `rejectHostSandboxes` to only the selected sandbox | The daemon receives the full plan catalog and today rejects a plan that contains any host block, which is the conservative behaviour. Narrowing is a separate, behavioural change outside this slice. |
